package daemon

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nft/internal/cellgw"
	"nft/internal/wsproto"
)

// v0.25.5 daemon side: ACME pair delivery (files + receipt) and the
// node-side precheck computation.

func testCertPair(t *testing.T, domain string, days int) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Duration(days) * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func statusJSON(t *testing.T, m *CellgwManager) map[string]any {
	t.Helper()
	st := m.Status()
	if st == nil {
		t.Fatal("Status() = nil")
	}
	var out map[string]any
	if err := json.Unmarshal(st.Status, &out); err != nil {
		t.Fatalf("status JSON: %v (%s)", err, st.Status)
	}
	return out
}

func TestCellgwCertDeliveryWritesFilesAndReceipt(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	certPEM, keyPEM := testCertPair(t, "gw.example.com", 90)
	want, err := cellgw.CertStatusFromPEM([]byte(certPEM))
	if err != nil {
		t.Fatal(err)
	}

	m.Apply(wsproto.CellgwConfig{Enabled: false, CertPEM: certPEM, KeyPEM: keyPEM})

	for _, p := range []string{m.certPath(), m.keyPath()} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("delivered file %s: %v", p, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v, want 0600", p, fi.Mode().Perm())
		}
	}
	out := statusJSON(t, m)
	rec, ok := out["cert_delivery"].(map[string]any)
	if !ok {
		t.Fatalf("status has no cert_delivery: %s", out)
	}
	if rec["ok"] != true || rec["fingerprint"] != want.Fingerprint {
		t.Fatalf("receipt = %+v, want ok + fingerprint %s", rec, want.Fingerprint)
	}
}

func TestCellgwCertDeliveryHalfPairRejected(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	certPEM, _ := testCertPair(t, "gw.example.com", 90)
	m.Apply(wsproto.CellgwConfig{Enabled: false, CertPEM: certPEM})
	if _, err := os.Stat(m.certPath()); !os.IsNotExist(err) {
		t.Fatal("half pair must not be written")
	}
	out := statusJSON(t, m)
	rec := out["cert_delivery"].(map[string]any)
	if rec["ok"] == true || rec["error"] == "" || rec["error"] == nil {
		t.Fatalf("receipt = %+v, want ok=false with an error", rec)
	}
}

func TestCellgwACMEProfilePathsPointAtDeliveredPair(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	certPEM, keyPEM := testCertPair(t, "gw.example.com", 90)

	prof := cellgw.DefaultProfile()
	prof.Enabled = true
	prof.Domain = "gw.example.com"
	prof.GatewayIP = "203.0.113.10"
	prof.ClientCIDRs = []string{"203.0.113.0/24"}
	prof.CertSource = cellgw.CertSourceACME
	prof.CertFile, prof.KeyFile = "", "" // panel document carries no local paths
	raw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	m.Apply(wsproto.CellgwConfig{Enabled: true, Config: raw, CertPEM: certPEM, KeyPEM: keyPEM})

	stored, err := os.ReadFile(m.configPath())
	if err != nil {
		t.Fatalf("child config not written: %v", err)
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal(stored, &cfg); err != nil {
		t.Fatal(err)
	}
	got := cfg.Profiles[0]
	if got.CertFile != m.certPath() || got.KeyFile != m.keyPath() {
		t.Fatalf("child cert paths = %q / %q, want the managed pair", got.CertFile, got.KeyFile)
	}
	m.Stop()
}

func TestCellgwPrecheckSections(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	m.portsFn = func() map[int]string { return map[int]string{853: "forwarding rule dns"} }
	certPEM, keyPEM := testCertPair(t, "gw.example.com", 90)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, []byte(certPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte(keyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	// Exit target: a local TCP listener standing in for the chain entry.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	prof := cellgw.DefaultProfile()
	prof.Domain = "gw.example.com"
	prof.GatewayIP = "203.0.113.10"
	prof.CertFile, prof.KeyFile = certPath, keyPath
	prof.ExitKind = cellgw.ExitChain
	prof.ExitChainAddr = ln.Addr().String()
	raw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	m.Precheck(raw)

	out := statusJSON(t, m)
	pc, ok := out["precheck"].(map[string]any)
	if !ok {
		t.Fatalf("status has no precheck: %v", out)
	}
	ports := pc["ports"].(map[string]any)
	if ports["ok"] != false {
		t.Fatalf("ports = %+v, want ok=false (853 taken by a forwarding rule)", ports)
	}
	blocking, _ := ports["blocking"].([]any)
	if len(blocking) == 0 || !strings.Contains(blocking[0].(string), "853") {
		t.Fatalf("ports blocking = %+v, want a Chinese 853 item", ports)
	}
	cert := pc["cert"].(map[string]any)
	if cert["ok"] != true {
		t.Fatalf("cert = %+v, want ok=true for a valid on-disk pair", cert)
	}
	exit := pc["exit"].(map[string]any)
	if exit["ok"] != true {
		t.Fatalf("exit = %+v, want ok=true (listener reachable)", exit)
	}
}

func TestCellgwPrecheckManualCertMissing(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	m.portsFn = func() map[int]string { return nil }
	prof := cellgw.DefaultProfile()
	prof.Domain = "gw.example.com"
	prof.GatewayIP = "203.0.113.10"
	prof.CertFile = filepath.Join(t.TempDir(), "nope.pem")
	prof.KeyFile = filepath.Join(t.TempDir(), "nope-key.pem")
	raw, _ := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	m.Precheck(raw)
	out := statusJSON(t, m)
	cert := out["precheck"].(map[string]any)["cert"].(map[string]any)
	if cert["ok"] != false || !strings.Contains(cert["detail"].(string), "不存在或不可读") {
		t.Fatalf("cert = %+v, want a missing-file failure in Chinese", cert)
	}
}
