package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNodeSecretUpgradeDrill is the old-database in-place upgrade drill
// for audit B1/B2/C5: a legacy database (plaintext node secrets, one
// secret shared by two nodes, plaintext settings secrets) is opened
// with the new code and must come out converted — token VALUES
// unchanged for unique secrets, duplicates re-issued, a UNIQUE index
// in place, settings encrypted — and a second Open must be a no-op.
func TestNodeSecretUpgradeDrill(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "panel.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := CreateNode(d, "node-a", "", "tok-alpha")
	if err != nil {
		t.Fatal(err)
	}
	// Roll the storage back to the legacy form: no unique index yet
	// (HashNodeSecrets installs it during the upgrade), plaintext
	// secrets, and two legacy nodes that SHARE one secret (the C5
	// impersonation setup).
	if _, err := d.Exec(`DROP INDEX IF EXISTS idx_nodes_secret_unique`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE nodes SET secret = 'tok-alpha', secret_hashed = 0 WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO nodes(name, address, secret, secret_hashed, roles, port_range, sort_order, created_at)
		VALUES ('node-b', '', 'shared-tok', 0, 3, '10001-60000', 90, 1), ('node-c', '', 'shared-tok', 0, 3, '10001-60000', 91, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := SetSetting(d, "cf_api_token", "plain-cf-token"); err != nil {
		t.Fatal(err)
	}
	if err := SetSetting(d, "cellgw_acme_account_key", "plain-acme-key"); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade open: %v", err)
	}
	defer d2.Close()

	secretOf := func(name string) (string, int) {
		var sec string
		var hashed int
		if err := d2.QueryRow(`SELECT secret, secret_hashed FROM nodes WHERE name = ?`, name).Scan(&sec, &hashed); err != nil {
			t.Fatal(err)
		}
		return sec, hashed
	}
	if sec, h := secretOf("node-a"); sec != HashToken("tok-alpha") || h != 1 {
		t.Fatalf("node-a not converted in place: hashed=%d secret=%q", h, sec)
	}
	bSec, bh := secretOf("node-b")
	cSec, ch := secretOf("node-c")
	if bh != 1 || ch != 1 {
		t.Fatalf("duplicates not converted: b hashed=%d c hashed=%d", bh, ch)
	}
	if bSec != HashToken("shared-tok") {
		t.Fatalf("first duplicate must keep the shared value, got %q", bSec)
	}
	if cSec == bSec || cSec == HashToken("shared-tok") || cSec == "shared-tok" {
		t.Fatalf("second duplicate must be re-issued, got %q", cSec)
	}
	// The UNIQUE index exists and rejects a new collision.
	var idx string
	if err := d2.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_nodes_secret_unique'`).Scan(&idx); err != nil {
		t.Fatalf("unique index missing: %v", err)
	}
	if _, err := d2.Exec(`INSERT INTO nodes(name, address, secret, secret_hashed, created_at) VALUES ('node-d', '', ?, 1, 1)`, HashToken("tok-alpha")); err == nil {
		t.Fatal("duplicate secret insert must fail under the unique index")
	}
	// Settings secrets converted and readable.
	if v, err := GetSettingSecret(d2, "cf_api_token"); err != nil || v != "plain-cf-token" {
		t.Fatalf("cf token after conversion: %q, %v", v, err)
	}
	if raw, _ := GetSetting(d2, "cf_api_token"); !strings.HasPrefix(raw, "senc1:") {
		t.Fatalf("cf token not encrypted at rest: %q", raw)
	}
	if v, err := GetSettingSecret(d2, "cellgw_acme_account_key"); err != nil || v != "plain-acme-key" {
		t.Fatalf("acme key after conversion: %q, %v", v, err)
	}
	// File permissions tightened (audit S1).
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("panel.db mode = %v, %v; want 0600", st.Mode().Perm(), err)
	}

	// Second open: idempotent, nothing changes.
	before, _ := GetSetting(d2, "cf_api_token")
	d2.Close()
	d3, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d3.Close()
	if after, _ := GetSetting(d3, "cf_api_token"); after != before {
		t.Fatal("second open re-encrypted an already-encrypted setting")
	}
	var sec3 string
	if err := d3.QueryRow(`SELECT secret FROM nodes WHERE name = 'node-a'`).Scan(&sec3); err != nil {
		t.Fatal(err)
	}
	if sec3 != HashToken("tok-alpha") {
		t.Fatal("second open changed node-a's secret")
	}
}

// TestCreateNodeRejectsDuplicateSecret covers C5 at the write path.
func TestCreateNodeRejectsDuplicateSecret(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := CreateNode(d, "one", "", "same-tok"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateNodeWithSecret(d, "two", "", "same-tok"); err == nil {
		t.Fatal("second node with the same secret must be rejected")
	}
}
