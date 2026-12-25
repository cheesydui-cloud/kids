package cellgw

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// v0.25.9 regression tests. Root cause of the real-machine failure
// they pin: the takeover listener was bound to 127.0.0.1 by default,
// but nftables REDIRECT rewrites the destination to the incoming
// interface's primary address (the node's public IP), never to
// loopback — so on a real node every redirected connection was reset
// by the kernel and the takeover counter stayed at 0, while DoT
// (bound to all interfaces) worked. The drill never caught it
// because the sandbox cannot run a real nft REDIRECT path.

// TestV0259TakeoverReachableViaNonLoopbackLocalAddr starts the
// takeover proxy the production way (profile defaults for the
// takeover address) and completes a full taken-over TLS connection
// dialed to a NON-loopback local address (127.0.0.2 stands in for the
// NIC/public address REDIRECT would land on). With the pre-fix
// loopback default the dial is refused outright; with the wildcard
// default the connection is taken over and echoes.
func TestV0259TakeoverReachableViaNonLoopbackLocalAddr(t *testing.T) {
	pki := newTestPKI(t)
	gwCert, gwKey, _ := pki.leaf(t, "gw.test")
	_, _, targetPair := pki.leaf(t, "example.test")

	targetLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{targetPair}})
	if err != nil {
		t.Fatal(err)
	}
	defer targetLn.Close()
	targetPort := targetLn.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := targetLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	cfg := DefaultProfile()
	cfg.Domain = "gw.test"
	cfg.GatewayIP = "127.0.0.1"
	cfg.ClientCIDRs = []string{"127.0.0.0/8"}
	cfg.CertFile, cfg.KeyFile = gwCert, gwKey
	cfg.DoTAddr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	// Production path for the takeover address: keep the host part
	// exactly as DefaultProfile ships it, only swap in a free port.
	defHost, _, err := net.SplitHostPort(cfg.TakeoverAddr)
	if err != nil {
		t.Fatalf("default TakeoverAddr %q: %v", cfg.TakeoverAddr, err)
	}
	takeoverPort := freePort(t)
	cfg.TakeoverAddr = net.JoinHostPort(defHost, fmt.Sprint(takeoverPort))
	cfg.withDefaults() // NewProxy does this too; be explicit about the chain
	if got := cfg.TakeoverAddr; !strings.HasPrefix(got, "0.0.0.0:") {
		t.Fatalf("takeover address after defaults = %q, want wildcard bind (loopback can never receive REDIRECTed connections)", got)
	}

	foreign := &fakeResolver{answers: map[string][]net.IP{
		"example.test": {net.ParseIP("93.184.216.34")},
	}}
	engine := NewEngine(cfg, RuleSets{}, &fakeResolver{answers: map[string][]net.IP{}}, foreign)
	md := &mapDialer{to: fmt.Sprintf("127.0.0.1:%d", targetPort)}
	proxy := NewProxy(cfg, engine, func() ExitDialer { return md })
	proxy.originalPort = func(net.Conn) (int, error) { return targetPort, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveErr := make(chan error, 1)
	go func() { serveErr <- proxy.ListenAndServe(ctx) }()

	// Dial the takeover port via a local address that is NOT
	// 127.0.0.1 — the shape a REDIRECTed packet arrives in. Retry
	// briefly to absorb the listener's startup race; a loopback-only
	// bind refuses forever, so the discrimination survives the retry.
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		Config:    &tls.Config{ServerName: "example.test", RootCAs: pki.caPool},
	}
	var conn net.Conn
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err = dialer.DialContext(context.Background(), "tcp", fmt.Sprintf("127.0.0.2:%d", takeoverPort))
		if err == nil {
			break
		}
		select {
		case serr := <-serveErr:
			t.Fatalf("takeover ListenAndServe exited: %v", serr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("takeover dial via non-loopback local address 127.0.0.2:%d failed: %v (listener bound to loopback only?)", takeoverPort, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("hello-v0259")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("hello-v0259"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("takeover echo read: %v", err)
	}
	if string(buf) != "hello-v0259" {
		t.Fatalf("echo mismatch: %q", buf)
	}
	if snap := engine.Counters.Snapshot(); snap.TakeoverConns < 1 {
		t.Fatalf("takeover counters = %+v, want TakeoverConns >= 1", snap)
	}
}

// TestV0259StoredLoopbackTakeoverAddrSelfHeals: profiles saved by
// older versions carry 127.0.0.1:15001 verbatim; withDefaults must
// rewrite any loopback takeover host to the wildcard (same port) so
// an upgraded node heals on its next start without a re-save, while
// a deliberate non-loopback bind is left alone.
func TestV0259StoredLoopbackTakeoverAddrSelfHeals(t *testing.T) {
	for in, want := range map[string]string{
		"127.0.0.1:15001":  "0.0.0.0:15001",
		"127.0.0.2:16001":  "0.0.0.0:16001",
		"localhost:15001":  "0.0.0.0:15001",
		"[::1]:15001":      "0.0.0.0:15001",
		"0.0.0.0:15001":    "0.0.0.0:15001",
		"192.0.2.10:15001": "192.0.2.10:15001", // deliberate NIC bind: untouched
		":15001":           ":15001",           // already wildcard
	} {
		p := DefaultProfile()
		p.TakeoverAddr = in
		p.withDefaults()
		if p.TakeoverAddr != want {
			t.Errorf("withDefaults TakeoverAddr %q -> %q, want %q", in, p.TakeoverAddr, want)
		}
	}
}

// TestV0259WildcardBindSafetyNetStillRendered: the wildcard bind is
// safe only because the input chain still drops every direct
// (unmarked) external hit on the takeover port and accepts just
// ct-marked redirected flows plus loopback. Pin both lines so the
// safety net cannot quietly rot.
func TestV0259WildcardBindSafetyNetStillRendered(t *testing.T) {
	out, err := RenderRules(applyTestProfile())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ct mark 0xce110000 tcp dport 15001 accept",
		"iifname \"lo\" tcp dport 15001 accept",
		"tcp dport 15001 drop",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered rules missing safety-net line %q\n--- got ---\n%s", want, out)
		}
	}
}
