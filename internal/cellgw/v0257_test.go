package cellgw

import (
	"crypto/tls"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// v0.25.7 regression tests for the real-iPhone lockout.
//
// Field evidence: gateway up, cert delivered, nft applied, port 853
// publicly open, observation mode on — yet the child's query counter
// stayed at 0: no DoT session from the iPhone ever got through.
// Drills (Go clients) always passed. Main suspect: the DoT TLS
// config set no ALPN, and iOS's DoT client — unlike Go's — requires
// the RFC 7858 "dot" protocol to be negotiated. These tests pin the
// fix (DoTTLSConfig announces "dot") and the new observability
// (connection / handshake-failure counters), so the next field
// failure names its layer instead of showing a bare 0.

// startDoTForTest brings up one engine + DoT listener with the given
// TLS config, mirroring the integration test's shape.
func startDoTForTest(t *testing.T, pki *testPKI, certFile, keyFile string, tlsCfg *tls.Config) (*Engine, string, func()) {
	t.Helper()
	port := freePort(t)
	cn := &fakeResolver{answers: map[string][]net.IP{
		"www.baidu.com": {net.ParseIP("110.242.68.3")},
	}}
	foreign := &fakeResolver{answers: map[string][]net.IP{
		"example.test": {net.ParseIP("93.184.216.34")},
	}}
	cfg := DefaultProfile()
	cfg.Domain = "gw.test"
	cfg.GatewayIP = "127.0.0.1"
	cfg.ClientCIDRs = []string{"127.0.0.0/8"}
	cfg.CertFile, cfg.KeyFile = certFile, keyFile
	cfg.DoTAddr = fmt.Sprintf("127.0.0.1:%d", port)
	sets := RuleSets{
		GeositeCN: NewDomainSet("baidu.com"),
		Ads:       NewDomainSet("doubleclick.net"),
		GeoIPCN:   NewCIDRSet("101.0.0.0/8"),
	}
	engine := NewEngine(cfg, sets, cn, foreign)
	servers, err := engine.StartServers(tlsCfg)
	if err != nil {
		t.Fatalf("start dns servers: %v", err)
	}
	return engine, fmt.Sprintf("127.0.0.1:%d", port), servers.Shutdown
}

func TestV0257StrictALPNClientConnects(t *testing.T) {
	pki := newTestPKI(t)
	certFile, keyFile, _ := pki.leaf(t, "gw.test")
	certs := NewCertStore(certFile, keyFile)

	engine, addr, stop := startDoTForTest(t, pki, certFile, keyFile, certs.DoTTLSConfig())
	defer stop()

	// A strict client in iOS's shape: ALPN offered, and anything
	// other than a negotiated "dot" is a failure.
	raw, err := tls.Dial("tcp", addr, &tls.Config{
		ServerName: "gw.test",
		RootCAs:    pki.caPool,
		NextProtos: []string{"dot"},
	})
	if err != nil {
		t.Fatalf("strict ALPN dial: %v", err)
	}
	if got := raw.ConnectionState().NegotiatedProtocol; got != "dot" {
		t.Fatalf("negotiated ALPN = %q, want \"dot\" (an iOS DoT client aborts here)", got)
	}
	_ = raw.Close()

	// Full DNS exchange over a strict-ALPN client.
	strict := &dns.Client{
		Net: "tcp-tls",
		TLSConfig: &tls.Config{
			ServerName: "gw.test",
			RootCAs:    pki.caPool,
			NextProtos: []string{"dot"},
		},
		Timeout: 5 * time.Second,
	}
	q := new(dns.Msg)
	q.SetQuestion("example.test.", dns.TypeA)
	resp, _, err := strict.Exchange(q, addr)
	if err != nil {
		t.Fatalf("strict DoT exchange: %v", err)
	}
	if ip := firstA(resp); ip == nil || ip.String() != "127.0.0.1" {
		t.Fatalf("strict DoT answer = %v, want gateway 127.0.0.1", ip)
	}

	// Back-compat: a client offering no ALPN at all (every Go drill
	// client ever used) must still get answers — the server having
	// NextProtos set must not lock them out.
	plain := &dns.Client{
		Net:       "tcp-tls",
		TLSConfig: &tls.Config{ServerName: "gw.test", RootCAs: pki.caPool},
		Timeout:   5 * time.Second,
	}
	if _, _, err := plain.Exchange(q, addr); err != nil {
		t.Fatalf("no-ALPN DoT exchange regressed: %v", err)
	}

	snap := engine.Counters.Snapshot()
	if snap.DoTConns < 3 {
		t.Fatalf("dot_conns = %d, want >= 3 (raw + strict + plain)", snap.DoTConns)
	}
	if snap.DoTHandshakeFails != 0 {
		t.Fatalf("dot_handshake_failures = %d, want 0 (last: %q)", snap.DoTHandshakeFails, snap.DoTHandshakeLastError)
	}

	// Control, proving the mechanism: against the OLD config (no
	// ALPN anywhere) the same strict dial completes TLS but
	// negotiates nothing — the exact spot where iOS walks away
	// while Go clients happily continue.
	_, addr2, stop2 := startDoTForTest(t, pki, certFile, keyFile, certs.TLSConfig())
	defer stop2()
	raw2, err := tls.Dial("tcp", addr2, &tls.Config{
		ServerName: "gw.test",
		RootCAs:    pki.caPool,
		NextProtos: []string{"dot"},
	})
	if err != nil {
		t.Fatalf("control dial: %v", err)
	}
	defer raw2.Close()
	if got := raw2.ConnectionState().NegotiatedProtocol; got != "" {
		t.Fatalf("control negotiated ALPN = %q, want \"\" (old config must stay ALPN-less for this test to mean anything)", got)
	}
}

func TestV0257HandshakeFailuresAreCounted(t *testing.T) {
	pki := newTestPKI(t)
	certFile, keyFile, _ := pki.leaf(t, "gw.test")
	certs := NewCertStore(certFile, keyFile)

	engine, addr, stop := startDoTForTest(t, pki, certFile, keyFile, certs.DoTTLSConfig())
	defer stop()

	// Failure 1: wrong SNI / untrusted name — the client aborts the
	// handshake after seeing the certificate.
	if _, err := tls.Dial("tcp", addr, &tls.Config{
		ServerName: "wrong.test",
		RootCAs:    pki.caPool,
		NextProtos: []string{"dot"},
	}); err == nil {
		t.Fatal("wrong-name dial unexpectedly succeeded")
	}

	// Port-scanner shape: connect and vanish without a ClientHello
	// (portchecker.co does this in the field). This knock is
	// deliberately NOT counted on: production semantics are that a
	// connection is counted when the accept loop takes it, and a
	// peer that resets before accept may legitimately never be
	// taken (the kernel/runtime can drop it from the backlog).
	// Asserting an exact count for this shape asserts something
	// the platform does not guarantee — v0.25.8 learned that the
	// hard way when this test flaked under CI load. It stays here
	// only to prove the counting path survives the shape.
	if c, err := net.Dial("tcp", addr); err != nil {
		t.Fatalf("bare dial: %v", err)
	} else {
		_ = c.Close()
	}

	// Failures 2-3: knocks made deterministic. Each writes one byte
	// of a truncated ClientHello and holds the connection briefly,
	// so the accept loop is certain to take it before it goes away:
	// the connection is counted, then the handshake fails on the
	// truncated record and that failure is counted too.
	for i := 0; i < 2; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("knock dial: %v", err)
		}
		if _, err := c.Write([]byte{0x16}); err != nil { // TLS record type: handshake, alone
			t.Fatalf("knock write: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
		_ = c.Close()
	}

	// The failures happen in the accept loop, asynchronously to the
	// client calls above; poll briefly. Every quantity asserted
	// below is part of the poll predicate: the counters are booked
	// serially inside Accept, so a value the poll did not wait for
	// can legitimately still be in flight when an earlier one lands
	// (that was the other half of the v0.25.7 CI flake).
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := engine.Counters.Snapshot()
		if snap.DoTHandshakeFails >= 2 && snap.DoTHandshakeLastError != "" && snap.DoTConns >= 3 {
			if snap.Queries != 0 {
				t.Fatalf("queries = %d, want 0 (nothing handshaked, nothing may be answered)", snap.Queries)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("handshake failures not observable: conns=%d fails=%d last=%q",
				snap.DoTConns, snap.DoTHandshakeFails, snap.DoTHandshakeLastError)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
