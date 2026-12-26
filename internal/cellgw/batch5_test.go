package cellgw

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// Audit D1: an IPv6 whitelist CIDR must be refused at save time with
// the reason, not stored to silently never match (and poison the
// nft table render).
func TestValidateForSaveRejectsIPv6Whitelist(t *testing.T) {
	p := ProfileConfig{
		Domain:          "gw.example.com",
		ClientCIDRs:     []string{"2001:db8::/32"},
		CNUpstreamDoH:   "https://dns.alidns.com/dns-query",
		ForeignUpstream: "8.8.8.8:53",
		ExitKind:        ExitDirect,
	}
	err := p.ValidateForSave()
	if err == nil || !strings.Contains(err.Error(), "IPv6") {
		t.Fatalf("IPv6 whitelist CIDR must be rejected with the reason, got: %v", err)
	}
	p.ClientCIDRs = []string{"203.0.113.0/24"}
	if err := p.ValidateForSave(); err != nil {
		t.Fatalf("IPv4 whitelist must pass: %v", err)
	}
}

// Audit D6: aRecords must only collect A records owned by the queried
// name or its CNAME chain — a poisoned answer's unrelated records are
// dropped.
func TestARecordsOnlyChainOwners(t *testing.T) {
	m := new(dns.Msg)
	m.Question = []dns.Question{{Name: "www.example.com.", Qtype: dns.TypeA}}
	m.Answer = []dns.RR{
		&dns.CNAME{Hdr: dns.RR_Header{Name: "www.example.com."}, Target: "cdn.example.net."},
		&dns.A{Hdr: dns.RR_Header{Name: "cdn.example.net."}, A: net.ParseIP("93.184.216.34")},
		&dns.A{Hdr: dns.RR_Header{Name: "evil.example.org."}, A: net.ParseIP("203.0.113.66")},
		&dns.A{Hdr: dns.RR_Header{Name: "www.example.com."}, A: net.ParseIP("93.184.216.35")},
	}
	ips := aRecords(m)
	if len(ips) != 2 {
		t.Fatalf("aRecords = %v, want the 2 chain-owned addresses", ips)
	}
	for _, ip := range ips {
		if ip.String() == "203.0.113.66" {
			t.Fatal("off-chain A record must not be collected")
		}
	}
	if !responseMatchesQuery(m, m) {
		t.Fatal("a response must match its own question")
	}
	other := new(dns.Msg)
	other.Question = []dns.Question{{Name: "other.example.com.", Qtype: dns.TypeA}}
	if responseMatchesQuery(m, other) {
		t.Fatal("a response for a different name must not match")
	}
}

// Audit A5: the exit-server guard refuses loopback/private/metadata
// literals and accepts a public literal.
func TestExitServerGuardBlocksLocal(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "192.168.1.1", "169.254.169.254", "10.0.0.5", "::1"} {
		if err := guardExitServer(host); err == nil {
			t.Fatalf("guardExitServer(%s) must refuse", host)
		}
	}
	if err := guardExitServer("93.184.216.34"); err != nil {
		t.Fatalf("guardExitServer(public) must pass: %v", err)
	}
	if _, err := exitServerHost(`{"type":"socks"}`); err == nil {
		t.Fatal("raw outbound JSON without a server field must be refused")
	}
	if h, err := exitServerHost(`{"type":"socks","server":"example.com"}`); err != nil || h != "example.com" {
		t.Fatalf("exitServerHost raw = %q, %v", h, err)
	}
}

// Audit D5: a fast-failing child trips the circuit breaker — the
// supervisor stops restarting and latches the reason.
func TestSupervisorBreakerLatches(t *testing.T) {
	oldMax, oldWin := breakerMaxFailures, breakerWindow
	breakerMaxFailures, breakerWindow = 3, time.Minute
	defer func() { breakerMaxFailures, breakerWindow = oldMax, oldWin }()

	dir := t.TempDir()
	script := filepath.Join(dir, "die.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sup := &Supervisor{Name: "die", Args: []string{script}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sup.Run(ctx)
	select {
	case <-sup.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("supervisor must stop on its own once the breaker trips")
	}
	if sup.Latched() == "" {
		t.Fatal("breaker latch reason must be recorded")
	}
	if sup.Restarts() > breakerMaxFailures {
		t.Fatalf("restarts = %d, want <= %d after latching", sup.Restarts(), breakerMaxFailures)
	}
}

// Audit D2: when a DNS serve goroutine dies after binding, the
// Servers error channel must carry the failure (the service Run
// selects on it and reports the gateway down instead of "running").
func TestServersErrorChannel(t *testing.T) {
	pki := newTestPKI(t)
	certFile, keyFile, _ := pki.leaf(t, "gw.test")
	cfg := DefaultProfile()
	cfg.Domain = "gw.test"
	cfg.GatewayIP = "127.0.0.1"
	cfg.ClientCIDRs = []string{"127.0.0.0/8"}
	cfg.CertFile, cfg.KeyFile = certFile, keyFile
	cfg.DoTAddr = "127.0.0.1:0"
	e := NewEngine(cfg, RuleSets{}, nil, nil)
	certs := NewCertStore(certFile, keyFile)
	s, err := e.StartServers(certs.TLSConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown()
	if s.Errors() == nil {
		t.Fatal("Servers must expose the serve-error channel")
	}
	// Give the serve goroutines a moment to actually start before
	// shutting down (miekg's Shutdown can race a not-yet-started
	// server and leave it serving).
	time.Sleep(300 * time.Millisecond)
	s.Shutdown()
	select {
	case <-s.Errors():
		// Any report (even a closed-server notice) proves the wiring;
		// Service.Run only treats it as fatal while the context is
		// live.
	case <-time.After(5 * time.Second):
		t.Fatal("serve goroutine exit must be reported on the error channel")
	}
}
