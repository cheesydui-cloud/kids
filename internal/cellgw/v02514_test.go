package cellgw

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// v0.25.14: listener-port takeover at child start. A stale cellgw
// child orphaned by a daemon replacement (agent upgrade/restart)
// holds :853 / the takeover port forever; before this fix every
// new child died in StartServers with a bind error and the daemon
// restart-looped it on a bare "exit status 2". These tests pin the
// claim: free ports pass instantly, a stranger's port is never
// touched (the start fails with the reason instead), a stale
// child of ours is reaped, and the fatal error lands verbatim in
// the status file the panel reads.

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func TestV02514ClaimPortsFreeImmediately(t *testing.T) {
	claims := []portClaim{{network: "tcp", addr: freeTCPAddr(t), label: "DoT"}}
	start := time.Now()
	if err := claimPorts(claims, 5*time.Second, nil, nil); err != nil {
		t.Fatalf("free port must claim cleanly: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("claim on a free port must not wait")
	}
}

func TestV02514ClaimPortsStrangerHolderFailsWithReason(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()
	claims := []portClaim{{network: "tcp", addr: addr, label: "DoT"}}
	killed := false
	err = claimPorts(claims, 600*time.Millisecond,
		func() []int { return nil }, // holder is not ours
		func(int) { killed = true })
	if err == nil {
		t.Fatal("a stranger-held port must fail the claim")
	}
	if !strings.Contains(err.Error(), addr) || !strings.Contains(err.Error(), "不是本网关的旧子进程") {
		t.Fatalf("error must name the port and the hands-off reason, got: %v", err)
	}
	if killed {
		t.Fatal("a stranger's process must never be terminated")
	}
	// The stranger's listener is untouched and still accepts.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("stranger listener disturbed: %v", err)
	}
	c.Close()
}

func TestV02514ClaimPortsReapsStaleChild(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	claims := []portClaim{{network: "tcp", addr: addr, label: "接管"}}
	var terminated []int
	err = claimPorts(claims, 5*time.Second,
		func() []int { return []int{4242} },
		func(pid int) {
			terminated = append(terminated, pid)
			ln.Close() // the stale child dies, its port frees
		})
	if err != nil {
		t.Fatalf("claim must succeed once the stale child is reaped: %v", err)
	}
	if len(terminated) != 1 || terminated[0] != 4242 {
		t.Fatalf("stale child must be terminated exactly once, got %v", terminated)
	}
}

// heldPortService builds a Service whose DoT port is already held
// by the given listener, on a short claim timeout.
func heldPortService(t *testing.T, held net.Listener) (*Service, NodeConfig, string) {
	t.Helper()
	old := childClaimTimeout
	childClaimTimeout = 800 * time.Millisecond
	t.Cleanup(func() { childClaimTimeout = old })

	dir := t.TempDir()
	certPEM, keyPEM := selfSignedCertPEM(t, "gw.example.com", 30)
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	p := DefaultProfile()
	p.Enabled = true
	p.Domain = "gw.example.com"
	p.GatewayIP = "203.0.113.10"
	p.ClientCIDRs = []string{"203.0.113.0/24"}
	p.CertFile = certPath
	p.KeyFile = keyPath
	p.DoTAddr = held.Addr().String()
	p.TakeoverAddr = freeTCPAddr(t)
	p.PlainDNSAddr = ""
	p.ExitKind = ExitDirect
	cfg := NodeConfig{Profiles: []ProfileConfig{p}, WorkDir: dir}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return svc, cfg, dir
}

func TestV02514RunFailureSurfacesInStatus(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	svc, _, _ := heldPortService(t, held)

	err = svc.Run(context.Background())
	if err == nil {
		t.Fatal("Run on a stranger-held DoT port must fail")
	}
	if !strings.Contains(err.Error(), "claim listener ports") {
		t.Fatalf("error must come from the port claim, got: %v", err)
	}
	if got := svc.Status().LastError; got != err.Error() {
		t.Fatalf("Status.LastError must carry the Run error verbatim:\n got: %q\nwant: %q", got, err.Error())
	}
}

// The panel-facing half of the observability fix: RunChild writes
// the fatal error into status.json itself, because the status loop
// never runs when the child dies at startup.
func TestV02514RunChildErrorLandsInStatusFile(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	_, cfg, dir := heldPortService(t, held)

	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := RunChild(cfgPath); rc != 2 {
		t.Fatalf("RunChild must exit 2 on a runtime (port claim) failure, got %d", rc)
	}
	b, err := os.ReadFile(filepath.Join(dir, "status.json"))
	if err != nil {
		t.Fatalf("status file must exist after a fatal child error: %v", err)
	}
	var st Status
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if st.Running {
		t.Fatal("status must say not-running after a fatal error")
	}
	if !strings.Contains(st.LastError, "claim listener ports") || !strings.Contains(st.LastError, held.Addr().String()) {
		t.Fatalf("status last_error must carry the verbatim reason, got: %q", st.LastError)
	}
}
