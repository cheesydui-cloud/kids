package db

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// B-1: a staged apply that crashed after the DB swap (panel.db already moved
// out of incoming, progress marker at "db") must resume and finish instead of
// erroring "快照缺少 panel.db" on every start (which main turns into Fatalf).
func TestApplyStagedMigrateResumesAfterDBSwap(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "panel.db")
	if err := os.WriteFile(dbPath, []byte("new-db-already-swapped"), 0o600); err != nil {
		t.Fatal(err)
	}
	inc := IncomingDir(dir)
	if err := os.MkdirAll(filepath.Join(inc, migrateBrandDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inc, migrateBrandDir, "logo.png"), []byte("logo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inc, MigrateReadyName), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inc, MigrateApplyProgressName), []byte("db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStagedMigrate(dbPath); err != nil {
		t.Fatalf("half-applied staged migrate must resume, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "brand", "logo.png")); err != nil {
		t.Fatalf("remaining brand step not applied: %v", err)
	}
	if _, err := os.Stat(inc); !os.IsNotExist(err) {
		t.Fatalf("incoming should be removed after resume, stat err=%v", err)
	}
	got, _ := os.ReadFile(dbPath)
	if string(got) != "new-db-already-swapped" {
		t.Fatalf("live db must stay the swapped one, got %q", got)
	}
}

// B-8: a ready snapshot older than the staged TTL must not be applied.
func TestApplyStagedMigrateIgnoresExpiredStaged(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "panel.db")
	if err := os.WriteFile(dbPath, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}
	inc := IncomingDir(dir)
	if err := os.MkdirAll(inc, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inc, migrateDBName), []byte("stale-snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * StagedMigrateMaxAge).UTC().Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(inc, MigrateReadyName), []byte(old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStagedMigrate(dbPath); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dbPath)
	if string(got) != "live" {
		t.Fatalf("expired staged snapshot was applied: %q", got)
	}
	if _, err := os.Stat(inc); !os.IsNotExist(err) {
		t.Fatal("expired staged snapshot should be cleaned up")
	}
	// Cancel entry point: stage again fresh, then cancel.
	if err := os.MkdirAll(inc, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(inc, migrateDBName), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(inc, MigrateReadyName), []byte(time.Now().UTC().Format(time.RFC3339)), 0o600)
	cancelled, err := CancelStagedMigrate(dir)
	if err != nil || !cancelled {
		t.Fatalf("CancelStagedMigrate = %v, %v", cancelled, err)
	}
	if _, err := os.Stat(inc); !os.IsNotExist(err) {
		t.Fatal("cancelled staged snapshot should be removed")
	}
}

// B-3: a failed copy of the subscription key must abort staging (no ready).
func TestStageIncomingFailsOnKeyCopyError(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, migrateDBName), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory where the key file should be makes copyFile fail on read.
	if err := os.MkdirAll(filepath.Join(src, migrateSubKeyName), 0o755); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := StageIncoming(dest, src); err == nil {
		t.Fatal("StageIncoming must fail when the key copy fails")
	}
	if _, err := os.Stat(ReadyMarker(dest)); !os.IsNotExist(err) {
		t.Fatal("ready marker must not be written after a failed stage")
	}
}

// B-5: pre-migrate backups get their own retention pool.
func TestPruneBackupsSeparatePools(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"panel-20260101-000000.db", "panel-20260102-000000.db",
		"panel-pre-migrate-20260101-000000.db", "panel-pre-migrate-20260102-000000.db", "panel-pre-migrate-20260103-000000.db",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruneBackups(dir, 2)
	got := map[string]bool{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		got[e.Name()] = true
	}
	if !got["panel-20260101-000000.db"] || !got["panel-20260102-000000.db"] {
		t.Errorf("daily backups must not be evicted by pre-migrate ones: %v", got)
	}
	if got["panel-pre-migrate-20260101-000000.db"] {
		t.Errorf("oldest pre-migrate backup should be pruned within its own pool: %v", got)
	}
	if !got["panel-pre-migrate-20260103-000000.db"] {
		t.Errorf("newest pre-migrate backup should be kept: %v", got)
	}
}

// handTar builds a migrate tarball from explicit entries (name -> bytes).
func handTar(t *testing.T, entries map[string][]byte, order []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, name := range order {
		body := entries[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// validDBBytes returns the bytes of a real panel DB with one user.
func validDBBytes(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "panel.db")
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateUser(d, "carol", "hash", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func manifestJSON(t *testing.T, dbBytes []byte, mutate func(*MigrateManifest)) []byte {
	t.Helper()
	sum := sha256.Sum256(dbBytes)
	man := MigrateManifest{
		Format: MigrateFormatV1, CreatedAt: time.Now().Unix(), PanelVersion: "v0.26.2",
		Users: 1, Nodes: 0, Rules: 0,
		Files: map[string]string{migrateDBName: hex.EncodeToString(sum[:])},
	}
	if mutate != nil {
		mutate(&man)
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// B-9: a file inside the tar that the manifest does not list must be rejected.
func TestExtractRejectsUnlistedFile(t *testing.T) {
	dbb := validDBBytes(t)
	pkg := handTar(t, map[string][]byte{
		migrateDBName: dbb, migrateManifestName: manifestJSON(t, dbb, nil), "evil.txt": []byte("x"),
	}, []string{migrateDBName, "evil.txt", migrateManifestName})
	dest := filepath.Join(t.TempDir(), "extract")
	if _, err := ExtractMigrateArchive(bytes.NewReader(pkg), dest); err == nil || !strings.Contains(err.Error(), "清单外") {
		t.Fatalf("unlisted file must be rejected, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, migrateDBName)); !os.IsNotExist(err) {
		t.Fatal("rejected extract must not leave a half package behind")
	}
}

// B-S5: manifest self-reported counts/version must not be trusted.
func TestExtractVerifiesManifestMetadata(t *testing.T) {
	dbb := validDBBytes(t)
	pkg := handTar(t, map[string][]byte{
		migrateDBName: dbb,
		migrateManifestName: manifestJSON(t, dbb, func(m *MigrateManifest) {
			m.Nodes, m.Rules = 999, 888
		}),
	}, []string{migrateDBName, migrateManifestName})
	dest := filepath.Join(t.TempDir(), "extract")
	man, err := ExtractMigrateArchiveWithVersion(bytes.NewReader(pkg), dest, "", "v0.26.2")
	if err != nil {
		t.Fatal(err)
	}
	if man.Nodes != 0 || man.Rules != 0 {
		t.Fatalf("counts must be re-counted from the DB, got nodes=%d rules=%d", man.Nodes, man.Rules)
	}
	// Package from a newer panel than the running binary: reject.
	newer := handTar(t, map[string][]byte{
		migrateDBName: dbb,
		migrateManifestName: manifestJSON(t, dbb, func(m *MigrateManifest) {
			m.PanelVersion = "v9.9.9"
		}),
	}, []string{migrateDBName, migrateManifestName})
	if _, err := ExtractMigrateArchiveWithVersion(bytes.NewReader(newer), filepath.Join(t.TempDir(), "x"), "", "v0.26.2"); err == nil {
		t.Fatal("package from a newer panel version must be rejected")
	}
}

// B-S3: an archive with too many entries is rejected and leaves nothing.
func TestExtractRejectsTooManyEntries(t *testing.T) {
	dbb := validDBBytes(t)
	entries := map[string][]byte{migrateDBName: dbb, migrateManifestName: manifestJSON(t, dbb, nil)}
	order := []string{migrateDBName}
	for i := 0; i < MaxExtractEntries+1; i++ {
		name := fmt.Sprintf("f%06d.txt", i)
		entries[name] = []byte("x")
		order = append(order, name)
	}
	order = append(order, migrateManifestName)
	pkg := handTar(t, entries, order)
	dest := filepath.Join(t.TempDir(), "extract")
	if _, err := ExtractMigrateArchive(bytes.NewReader(pkg), dest); err == nil {
		t.Fatal("entry-count cap must reject the archive")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("rejected extract must remove the destination dir")
	}
}

// B-S4: concurrent staging must never mix two packages.
func TestStageIncomingConcurrentConsistent(t *testing.T) {
	mk := func(tag string) string {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, migrateDBName), []byte("db-"+tag), 0o600)
		_ = os.WriteFile(filepath.Join(dir, migrateSubKeyName), []byte("key-"+tag), 0o600)
		return dir
	}
	srcA, srcB := mk("A"), mk("B")
	dest := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		for _, src := range []string{srcA, srcB} {
			wg.Add(1)
			go func(src string) {
				defer wg.Done()
				_ = StageIncoming(dest, src)
			}(src)
		}
	}
	wg.Wait()
	dbb, err := os.ReadFile(filepath.Join(IncomingDir(dest), migrateDBName))
	if err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(filepath.Join(IncomingDir(dest), migrateSubKeyName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimPrefix(string(dbb), "db-") != strings.TrimPrefix(string(key), "key-") {
		t.Fatalf("staged package is mixed: db=%q key=%q", dbb, key)
	}
}

// B-11: the pre-migrate backup of the live DB is owner-only.
func TestApplyStagedMigrateBackupPermissions(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "panel.db")
	d, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateUser(d, "dave", "hash", "admin"); err != nil {
		t.Fatal(err)
	}
	d.Close()
	// Stage a minimal incoming snapshot (raw file swap is enough here).
	inc := IncomingDir(dir)
	if err := os.MkdirAll(inc, 0o700); err != nil {
		t.Fatal(err)
	}
	newDB := validDBBytes(t)
	if err := os.WriteFile(filepath.Join(inc, migrateDBName), newDB, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inc, MigrateReadyName), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStagedMigrate(dbPath); err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(dir, "backups")
	st, err := os.Stat(bakDir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("backups dir mode = %o, want 700", st.Mode().Perm())
	}
	entries, _ := os.ReadDir(bakDir)
	if len(entries) != 1 {
		t.Fatalf("expected one pre-migrate backup, got %d", len(entries))
	}
	fi, _ := entries[0].Info()
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("pre-migrate backup mode = %o, want 600", fi.Mode().Perm())
	}
}

// B-S1: a failed WAL checkpoint must surface, not silently degrade.
func TestWalCheckpointTruncateFailureSurfaced(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	d.Close() // closed handle: checkpoint must error
	if err := walCheckpointTruncate(d); err == nil {
		t.Fatal("checkpoint on a closed DB must return an error")
	}
}

// B-6 (db half): an audit row written into a DB file lands in that DB.
func TestWriteAuditToDBFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "panel.db")
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	uid, err := CreateUser(d, "erin", "hash", "admin")
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	if err := WriteAuditToDBFile(p, uid, "settings.migrate_import", "", "users=1"); err != nil {
		t.Fatal(err)
	}
	d2, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	logs, total, err := ListAuditLogs(d2, AuditFilter{Query: "migrate_import"})
	if err != nil || total != 1 || len(logs) != 1 {
		t.Fatalf("audit in target db: total=%d err=%v", total, err)
	}
}
