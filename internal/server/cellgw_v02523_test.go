package server

import (
	"crypto/tls"
	"encoding/json"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// v0.25.23 regression: the full production chain for ACME cert
// delivery — store via the ACME manager's own calls (cert plain, key
// via SetSettingSecret since the v0.25.16 B2 encryption), assemble
// the push, and run the agent-side pair check. Before the fix,
// buildCellgwPush read the key with plain GetSetting and shipped the
// senc1: ciphertext, so the agent failed with exactly the production
// error "tls: failed to find any PEM data in key input" while the
// card showed a healthy issued certificate.
func TestACMECertDeliverySurvivesEncryptedStorage(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	n := mkCellgwNode(t, d, "repro-acme-delivery", "203.0.113.7")

	certPEM, keyPEM := makeTestCertPEM(t, "gw.example.com", 90)
	// Layer 1+2: exactly what cellgw_acme.go's store path does.
	if err := db.SetSetting(d, cellgwACMECertSetting(n.ID), certPEM); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSettingSecret(d, cellgwACMEKeySetting(n.ID), keyPEM); err != nil {
		t.Fatal(err)
	}
	rawStored, _ := db.GetSetting(d, cellgwACMEKeySetting(n.ID))
	t.Logf("layer2 stored key form: prefix=%q len=%d", rawStored[:min(6, len(rawStored))], len(rawStored))

	prof := repoBaseProfile()
	prof.CertSource = cellgw.CertSourceACME
	prof.CertFile, prof.KeyFile = "", ""
	cfg := cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}}
	rawBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetCellgwConfig(d, n.ID, true, string(rawBytes)); err != nil {
		t.Fatal(err)
	}
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Layer 3: delivery assembly.
	push := s.Hub.buildCellgwPush(n.ID, true, string(raw))
	if push.CertPEM == "" || push.KeyPEM == "" {
		t.Fatalf("push pair incomplete: cert %d bytes, key %d bytes", len(push.CertPEM), len(push.KeyPEM))
	}
	t.Logf("layer3 pushed key form: prefix=%q", push.KeyPEM[:min(6, len(push.KeyPEM))])
	// Layer 4: the agent's exact check (daemon/cellgw.go applyCertDelivery).
	if _, err := tls.X509KeyPair([]byte(push.CertPEM), []byte(push.KeyPEM)); err != nil {
		t.Fatalf("agent pair check failed: %v", err)
	}
	if !strings.HasPrefix(push.KeyPEM, "-----BEGIN") {
		t.Fatalf("pushed key is not PEM: %q...", push.KeyPEM[:min(20, len(push.KeyPEM))])
	}
}
