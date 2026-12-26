//go:build linux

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
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nft/internal/cellgw"
	"nft/internal/wsproto"
)

// v0.25.14 regression, end to end at the daemon level: a cellgw
// child orphaned by a PREVIOUS daemon (here: started by hand, the
// way a child survives when its daemon is replaced by an agent
// upgrade) holds the gateway ports. The new daemon has no handle
// on it — the v0.25.13 generation join cannot help — so on
// v0.25.13 every child the new daemon started died in StartServers
// ("bind: address already in use", exit status 2, restart loop,
// frozen counters). With the child's own listener-port claim, the
// first Apply under the new daemon must reap the orphan and the
// gateway must come up — the exact self-heal the operator gets
// from "upgrade, then save the config once".

func buildAgentBinary(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH")
	}
	bin := filepath.Join(t.TempDir(), "nft-agent")
	cmd := exec.Command(goBin, "build", "-o", bin, "./cmd/nft-agent")
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build nft-agent: %v\n%s", err, out)
	}
	return bin
}

func daemonTestCert(t *testing.T, dir string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "gw.example.com"},
		DNSNames:     []string{"gw.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func freePortAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// cellgwChildPids lists live processes whose cmdline marks them as
// a cellgw child of the given config path.
func cellgwChildPids(cfgPath string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(raw), "\x00")
		hasCellgw, hasCfg := false, false
		for _, a := range args {
			if a == "cellgw" {
				hasCellgw = true
			}
			if a == cfgPath {
				hasCfg = true
			}
		}
		if hasCellgw && hasCfg {
			out = append(out, pid)
		}
	}
	return out
}

func TestV02514OrphanChildFromPreviousDaemonIsReaped(t *testing.T) {
	bin := buildAgentBinary(t)
	dir := t.TempDir()
	certPath, keyPath := daemonTestCert(t, dir)

	prof := cellgw.DefaultProfile()
	prof.Enabled = true
	prof.Domain = "gw.example.com"
	prof.GatewayIP = "203.0.113.10"
	prof.ClientCIDRs = []string{"203.0.113.0/24"}
	prof.CertFile = certPath
	prof.KeyFile = keyPath
	prof.DoTAddr = freePortAddr(t)
	prof.TakeoverAddr = freePortAddr(t)
	prof.PlainDNSAddr = ""
	prof.ExitKind = cellgw.ExitDirect

	cfg := cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}, WorkDir: dir}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	// The orphan: a child started outside any daemon's supervision
	// (the previous daemon's survivor). It binds the ports and
	// reports itself running.
	logFile, err := os.Create(filepath.Join(dir, "orphan.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	orphan := exec.Command(bin, "cellgw", "--config", cfgPath)
	orphan.Stdout = logFile
	orphan.Stderr = logFile
	if err := orphan.Start(); err != nil {
		t.Fatal(err)
	}
	orphanDone := make(chan error, 1)
	go func() { orphanDone <- orphan.Wait() }()
	defer func() {
		_ = orphan.Process.Kill()
	}()

	statusPath := filepath.Join(dir, "status.json")
	waitStatus := func(wantRunning bool, what string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(statusPath); err == nil {
				var st cellgw.Status
				if json.Unmarshal(b, &st) == nil && st.Running == wantRunning {
					return
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("status.json never showed running=%v (%s)", wantRunning, what)
	}
	waitStatus(true, "orphan child up")

	// A NEW daemon (fresh manager, same state dir) applies the same
	// config — the post-upgrade "save once" moment.
	r := &fakeCellgwNftRunner{}
	m := NewCellgwManager(dir)
	m.exePath = bin
	m.applier = &cellgw.NftApplier{
		Runner:       r,
		IsRoot:       func() bool { return true },
		NftAvailable: func() bool { return true },
	}
	pushRaw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	m.Apply(wsproto.CellgwConfig{Enabled: true, Config: pushRaw})
	defer m.Stop()

	// The orphan must be reaped by the new child's port claim…
	select {
	case <-orphanDone:
	case <-time.After(20 * time.Second):
		t.Fatal("orphan child survived the new daemon's first Apply")
	}
	// …and exactly one child — the new daemon's — stays alive.
	deadline := time.Now().Add(20 * time.Second)
	for {
		pids := cellgwChildPids(cfgPath)
		if len(pids) == 1 && pids[0] != orphan.Process.Pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("want exactly one live cellgw child (the new daemon's), got %v (orphan was %d)", pids, orphan.Process.Pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if st := m.Status(); st == nil || !st.Running {
		t.Fatalf("manager must report the gateway running after the takeover, got %+v", st)
	}
}
