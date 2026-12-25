package cellgw

import (
	"crypto/tls"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// v0.25.8 regression tests for the dotListener Accept hardening.
//
// miekg/dns's serveTCP retries only Accept errors that are
// Temporary net.Errors and treats every other one as fatal — it
// returns and its deferred Close tears the listener down. A queued
// connection the peer resets before accept can surface from the
// raw listener as ECONNABORTED / ECONNRESET, whose Temporary()
// classification is not guaranteed: one unlucky knock could take
// the whole DoT listener with it on a real node. dotListener now
// swallows that transient class itself (see dns.go). These tests
// pin both halves of the contract: transient errors are survived,
// a closed listener still kills Accept.

// acceptFlakeListener returns the queued errors from its first
// Accept calls, then delegates to the wrapped listener.
type acceptFlakeListener struct {
	net.Listener
	mu    sync.Mutex
	fails []error
}

func (l *acceptFlakeListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if len(l.fails) > 0 {
		err := l.fails[0]
		l.fails = l.fails[1:]
		l.mu.Unlock()
		return nil, err
	}
	l.mu.Unlock()
	return l.Listener.Accept()
}

// temporaryNetError is a net.Error that reports Temporary(),
// standing in for transient failures that carry no errno.
type temporaryNetError struct{}

func (temporaryNetError) Error() string   { return "temporary accept failure (test)" }
func (temporaryNetError) Timeout() bool   { return false }
func (temporaryNetError) Temporary() bool { return true }

func acceptErr(errno syscall.Errno) error {
	return &net.OpError{Op: "accept", Net: "tcp", Err: errno}
}

func TestV0258TransientAcceptErrorsDoNotKillDoT(t *testing.T) {
	pki := newTestPKI(t)
	certFile, keyFile, _ := pki.leaf(t, "gw.test")
	certs := NewCertStore(certFile, keyFile)

	// Same engine shape as startDoTForTest, but the listener stack
	// is assembled by hand so the flake injector can sit under
	// dotListener.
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
	sets := RuleSets{
		GeositeCN: NewDomainSet("baidu.com"),
		Ads:       NewDomainSet("doubleclick.net"),
		GeoIPCN:   NewCIDRSet("101.0.0.0/8"),
	}
	engine := NewEngine(cfg, sets, cn, foreign)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	flaky := &acceptFlakeListener{Listener: ln, fails: []error{
		acceptErr(syscall.ECONNABORTED), // peer reset before accept
		acceptErr(syscall.ECONNRESET),   // same class, other spelling
		acceptErr(syscall.EMFILE),       // momentary fd exhaustion
		temporaryNetError{},             // Temporary() net.Error, no errno
	}}
	dl := &dotListener{Listener: flaky, tlsCfg: certs.DoTTLSConfig(), stats: &engine.Counters}
	srv := &dns.Server{Net: "tcp-tls", Listener: dl, Handler: engine}
	go func() { _ = srv.ActivateAndServe() }()
	defer func() { _ = srv.Shutdown() }()

	// A normal strict-ALPN DoT exchange must complete even though
	// the first four raw Accept calls failed transiently: with the
	// errors reaching serveTCP unfiltered, the non-Temporary
	// spellings would have ended the serve loop before this dial.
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
		t.Fatalf("DoT exchange after transient accept errors: %v", err)
	}
	if ip := firstA(resp); ip == nil || ip.String() != "127.0.0.1" {
		t.Fatalf("answer = %v, want gateway 127.0.0.1", ip)
	}

	// And the listener is still alive for the next client.
	q2 := new(dns.Msg)
	q2.SetQuestion("www.baidu.com.", dns.TypeA)
	resp2, _, err := strict.Exchange(q2, addr)
	if err != nil {
		t.Fatalf("second DoT exchange (listener should still serve): %v", err)
	}
	if ip := firstA(resp2); ip == nil || ip.String() != "110.242.68.3" {
		t.Fatalf("second answer = %v, want direct 110.242.68.3", ip)
	}

	snap := engine.Counters.Snapshot()
	if snap.DoTConns < 2 {
		t.Fatalf("dot_conns = %d, want >= 2 (both exchanges accepted)", snap.DoTConns)
	}
	if snap.DoTHandshakeFails != 0 {
		t.Fatalf("dot_handshake_failures = %d, want 0 (accept flakes are not handshake failures)", snap.DoTHandshakeFails)
	}
}

func TestV0258ClosedListenerStaysFatal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_ = ln.Close()

	dl := &dotListener{Listener: ln, stats: &Counters{}}
	done := make(chan error, 1)
	go func() {
		_, err := dl.Accept()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Accept on closed listener returned nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Accept on closed listener did not return (closed must stay fatal, not be swallowed)")
	}
}
