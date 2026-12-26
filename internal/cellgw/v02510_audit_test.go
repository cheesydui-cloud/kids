package cellgw

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// Regression tests for the v0.25.10 full-chain audit fixes. Each test
// names the audit finding it pins; several reproduce the exact
// real-node signature (counters green, data plane dead) that the
// pre-fix code produced.

func pollUntil(t *testing.T, budget time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// --- Audit takeover-S2: transient Accept errors must not kill the
// takeover listener (and with it, via Service.Run, the whole child).

type acceptScriptListener struct {
	net.Listener
	calls  atomic.Int32
	failOn int32 // number of initial transient failures
	conn   net.Conn
}

func (l *acceptScriptListener) Accept() (net.Conn, error) {
	n := l.calls.Add(1)
	if n <= l.failOn {
		return nil, &os.SyscallError{Syscall: "accept", Err: syscall.ECONNABORTED}
	}
	return l.conn, nil
}

func TestTakeoverListenerSwallowsTransientAcceptErrors(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	wrapped := &takeoverListener{Listener: &acceptScriptListener{failOn: 3, conn: c1}}
	conn, err := wrapped.Accept()
	if err != nil {
		t.Fatalf("transient accept errors leaked out of the listener: %v", err)
	}
	if conn != c1 {
		t.Fatal("wrapper returned the wrong connection")
	}
	// A fatal error (closed listener) still propagates.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	wrapped2 := &takeoverListener{Listener: ln}
	if _, err := wrapped2.Accept(); err == nil {
		t.Fatal("closed-listener error must propagate, not be swallowed")
	}
}

// --- Audit takeover-S3: sniff failure + unique association must
// still take the connection over (server-speaks-first protocols:
// IMAP 993 / POP3 995 / SMTP never send the first byte, so sniffing
// can only fail — before the fix those connections died even when
// the cache knew the target).

func TestSniffFailureFallsBackToAssoc(t *testing.T) {
	engine, _, _ := testEngine() // whitelist 100.64.0.0/10; foreign knows example.com
	engine.Assoc().Record(clientIP, "example.com")

	// Echo target for the rescued connection.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { defer c.Close(); _, _ = io.Copy(c, c) }(c)
		}
	}()

	dialer := &mapDialer{to: echoLn.Addr().String()}
	p := NewProxy(engine.cfg, engine, func() ExitDialer { return dialer })
	p.originalPort = func(net.Conn) (int, error) { return 993, nil }

	// A genuine socket pair whose client side is ALREADY closed:
	// the sniff fails at the first byte (EOF), deterministically.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- c
		}
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	serverSide := <-accepted
	defer serverSide.Close()
	_ = client.Close() // vanish before the proxy sniffs anything

	wrapped := &remoteConn{Conn: serverSide, remote: &net.TCPAddr{IP: clientIP, Port: 40003}}
	p.handle(wrapped)

	snap := engine.Counters.Snapshot()
	if snap.TakeoverConns != 1 {
		t.Fatalf("takeover conns = %d, want 1 — the assoc rescue did not dial (no-target=%d, reason=%q)",
			snap.TakeoverConns, snap.TakeoverNoTarget, snap.TakeoverLastNoTargetErr)
	}
	if snap.TakeoverNoTarget != 0 {
		t.Fatalf("no-target = %d, want 0", snap.TakeoverNoTarget)
	}
}

// --- Audit takeover-S4: relay must not truncate a half-closing
// client's response.

func TestRelayCountedWaitsForBothDirections(t *testing.T) {
	pair := func(t *testing.T) (end1, end2 net.Conn) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		type res struct {
			c   net.Conn
			err error
		}
		acc := make(chan res, 1)
		go func() {
			c, err := ln.Accept()
			acc <- res{c, err}
		}()
		d, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		a := <-acc
		if a.err != nil {
			t.Fatal(a.err)
		}
		return d, a.c
	}

	phoneSide, relaySide := pair(t)
	upOut, targetSide := pair(t)
	defer phoneSide.Close()
	defer targetSide.Close()

	// Target: read the request until EOF (the phone's half-close
	// propagated through the relay), wait a beat, then answer and
	// close — the classic server-speaks-after-full-request shape.
	go func() {
		_, _ = io.Copy(io.Discard, targetSide)
		time.Sleep(400 * time.Millisecond)
		_, _ = io.WriteString(targetSide, "FULL-RESPONSE")
		_ = targetSide.Close()
	}()

	var counter atomic.Uint64
	relayDone := make(chan struct{})
	go func() {
		relayCounted(relaySide, upOut, &counter)
		close(relayDone)
	}()

	if _, err := phoneSide.Write([]byte("REQ")); err != nil {
		t.Fatal(err)
	}
	if err := phoneSide.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	// While the response is still pending, the relay must NOT have
	// returned: pre-fix it returned on the first direction's EOF and
	// the caller closed both sockets, truncating the reply.
	select {
	case <-relayDone:
		t.Fatal("relay returned after the first direction ended — half-close truncation is back")
	case <-time.After(200 * time.Millisecond):
	}
	_ = phoneSide.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, err := io.ReadAll(phoneSide)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if string(got) != "FULL-RESPONSE" {
		t.Fatalf("response = %q, want the full %q", got, "FULL-RESPONSE")
	}
	select {
	case <-relayDone:
	case <-time.After(3 * time.Second):
		t.Fatal("relay never finished after both directions ended")
	}
}

// --- Audit DNS: synthesized NODATA carries an SOA (negative TTL),
// the L3 fallback is counted separately, and SERVFAILs count as
// nothing.

func TestV02510NODATAHasSOA(t *testing.T) {
	engine, _, _ := testEngine()
	for _, qtype := range []uint16{dns.TypeAAAA, dns.TypeHTTPS, dns.TypeSVCB} {
		q := new(dns.Msg)
		q.SetQuestion("example.com.", qtype)
		resp := engine.Decide(context.Background(), q, clientIP)
		if resp.Rcode != dns.RcodeSuccess {
			t.Fatalf("qtype %d: rcode = %d, want NOERROR (NODATA)", qtype, resp.Rcode)
		}
		if len(resp.Answer) != 0 {
			t.Fatalf("qtype %d: NODATA must have an empty answer", qtype)
		}
		var soa *dns.SOA
		for _, rr := range resp.Ns {
			if s, ok := rr.(*dns.SOA); ok {
				soa = s
			}
		}
		if soa == nil {
			t.Fatalf("qtype %d: no SOA in authority — clients get no negative TTL and re-ask forever", qtype)
		}
		if soa.Minttl != 60 || soa.Hdr.Ttl != 60 {
			t.Fatalf("qtype %d: SOA minttl/ttl = %d/%d, want 60/60", qtype, soa.Minttl, soa.Hdr.Ttl)
		}
	}
}

func TestV02510DirectFallbackAndFailureCounting(t *testing.T) {
	// Domestic resolver dead, foreign alive: a CN name's answer is
	// the L3 fallback — counted as fallback, not as a clean direct.
	cn := &fakeResolver{err: errors.New("doh down")}
	foreign := &fakeResolver{answers: map[string][]net.IP{
		"www.baidu.com": {net.ParseIP("110.242.68.3")},
	}}
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.ClientCIDRs = []string{"100.64.0.0/10"}
	cfg.CertFile, cfg.KeyFile = "x", "y"
	sets := RuleSets{GeositeCN: NewDomainSet("baidu.com"), Ads: NewDomainSet(), GeoIPCN: NewCIDRSet("101.0.0.0/8")}
	engine := NewEngine(cfg, sets, cn, foreign)
	resp := engine.Decide(context.Background(), queryA("www.baidu.com"), clientIP)
	if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) == 0 {
		t.Fatalf("fallback answer missing: rcode=%d answers=%d", resp.Rcode, len(resp.Answer))
	}
	s := engine.Counters.Snapshot()
	if s.DirectAnswers != 1 || s.DirectFallback != 1 {
		t.Fatalf("direct/fallback = %d/%d, want 1/1", s.DirectAnswers, s.DirectFallback)
	}

	// BOTH resolvers dead: SERVFAIL, and neither counter may move —
	// "counted but never answered" is the dishonesty being removed.
	engine2 := NewEngine(cfg, sets,
		&fakeResolver{err: errors.New("doh down")},
		&fakeResolver{err: errors.New("udp down")})
	resp2 := engine2.Decide(context.Background(), queryA("www.baidu.com"), clientIP)
	if resp2.Rcode != dns.RcodeServerFailure {
		t.Fatalf("rcode = %d, want SERVFAIL", resp2.Rcode)
	}
	s2 := engine2.Counters.Snapshot()
	if s2.DirectAnswers != 0 || s2.DirectFallback != 0 {
		t.Fatalf("failed query counted: direct=%d fallback=%d, want 0/0", s2.DirectAnswers, s2.DirectFallback)
	}

	// Gateway answer with NO gateway IP: SERVFAIL, 网关答 must not move.
	cfg3 := DefaultProfile()
	cfg3.Domain = "gw.example.com"
	cfg3.ClientCIDRs = []string{"100.64.0.0/10"}
	cfg3.CertFile, cfg3.KeyFile = "x", "y"
	cfg3.CustomProxy = []string{"proxy.example"}
	engine3 := NewEngine(cfg3, sets, cn, foreign)
	resp3 := engine3.Decide(context.Background(), queryA("proxy.example"), clientIP)
	if resp3.Rcode != dns.RcodeServerFailure {
		t.Fatalf("rcode = %d, want SERVFAIL", resp3.Rcode)
	}
	if got := engine3.Counters.Snapshot().GatewayAnswers; got != 0 {
		t.Fatalf("gateway answers = %d on a SERVFAIL, want 0", got)
	}
}

func TestV02510NonAPassthroughChoosesUpstream(t *testing.T) {
	engine, cn, foreign := testEngine()
	mkQ := func(name string, qtype uint16) *dns.Msg {
		q := new(dns.Msg)
		q.SetQuestion(dns.Fqdn(name), qtype)
		return q
	}
	// Domestic name's TXT goes to the DOMESTIC resolver (pre-fix:
	// everything non-A went foreign).
	engine.Decide(context.Background(), mkQ("www.baidu.com", dns.TypeTXT), clientIP)
	if cn.calls != 1 || foreign.calls != 0 {
		t.Fatalf("CN TXT: cn/foreign calls = %d/%d, want 1/0", cn.calls, foreign.calls)
	}
	// Foreign name's TXT still goes foreign.
	engine.Decide(context.Background(), mkQ("example.com", dns.TypeTXT), clientIP)
	if foreign.calls != 1 {
		t.Fatalf("foreign TXT: foreign calls = %d, want 1", foreign.calls)
	}
}

// --- Audit exit-S1: sing-box config rejection is a build error with
// the binary's own words; a crash-looping sing-box surfaces in the
// status instead of a frozen "running".

func TestV02510SingBoxCheckRejectionFailsBuild(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sing-box")
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"sing-box version 1.12.0\"; exit 0; fi\nif [ \"$1\" = \"check\" ]; then echo 'FATAL bad config field' >&2; exit 1; fi\nsleep 5\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := linkService(t, "trojan://pw@203.0.113.42:443?sni=t.example.com#x", bin)
	_, _, err := svc.buildExit(context.Background())
	if err == nil {
		t.Fatal("a config sing-box itself rejects must fail the build")
	}
	if !strings.Contains(err.Error(), "rejected the generated config") || !strings.Contains(err.Error(), "FATAL bad config field") {
		t.Fatalf("error must carry sing-box's own complaint: %v", err)
	}
}

func TestV02510SingBoxCrashLoopSurfacesInStatus(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sing-box")
	// check passes, version fine, run dies instantly every time.
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"sing-box version 1.12.0\"; exit 0; fi\nif [ \"$1\" = \"check\" ]; then exit 0; fi\necho 'boom: cannot start' >&2; exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := linkService(t, "trojan://pw@203.0.113.42:443?sni=t.example.com#x", bin)
	ctx, cancel := context.WithCancel(context.Background())
	if _, _, err := svc.buildExit(ctx); err != nil {
		cancel()
		t.Fatalf("buildExit: %v", err)
	}
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		svc.statusLoop(ctx)
	}()
	// Join both background loops before returning (v0.25.11 flake
	// fix): cancel() alone only signals — statusLoop performs one
	// final status.json write on ctx.Done and the supervisor may be
	// mid-restart, so t.TempDir's RemoveAll cleanup raced both and
	// intermittently failed with "directory not empty" under load.
	defer func() {
		cancel()
		<-statusDone
		if svc.singbox != nil && svc.singbox.sup != nil {
			<-svc.singbox.sup.Done()
		}
	}()
	// The panel sees the child's status.json (written by the status
	// loop every 10s), so assert on THAT document, not on the
	// in-memory snapshot — the supervisor's first restart lands
	// within ~1s, so the second sample must show it.
	readStatus := func() Status {
		b, err := os.ReadFile(filepath.Join(svc.cfg.WorkDir, "status.json"))
		if err != nil {
			return Status{}
		}
		var st Status
		_ = json.Unmarshal(b, &st)
		return st
	}
	pollUntil(t, 15*time.Second, "crash-looping sing-box to surface restarts + last exit in status.json", func() bool {
		st := readStatus()
		return st.SingBoxRestarts >= 1 && st.SingBoxError != ""
	})
	st := readStatus()
	found := false
	for _, ev := range st.Events {
		if strings.Contains(ev.Text, "sing-box") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no sing-box restart event in the ring: %+v", st.Events)
	}
}

// --- Audit exit-S4/S2: probe needs BOTH targets dead to count a
// failure, and the first probe runs at startup, not after a minute.

type hostGateDialer struct {
	blocked map[string]bool // host substring -> refuse
	inner   string          // real address to dial for allowed hosts
}

func (d *hostGateDialer) Kind() string { return ExitSingBox }
func (d *hostGateDialer) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	for b := range d.blocked {
		if strings.Contains(addr, b) {
			return nil, errors.New("dial " + addr + ": connection refused (gate)")
		}
	}
	var nd net.Dialer
	return nd.DialContext(ctx, "tcp", d.inner)
}

func TestV02510ProbeDualTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	srvAddr := srv.Listener.Addr().String()

	oldFallback := probeURLFallback
	probeURLFallback = srv.URL + "/generate_204"
	defer func() { probeURLFallback = oldFallback }()

	// Primary target's host is gated off; fallback flows: NO failure.
	gated := &hostGateDialer{blocked: map[string]bool{"gstatic.invalid": true}, inner: srvAddr}
	m := NewExitManager(gated)
	m.SetProbeURL("http://gstatic.invalid:18081/generate_204")
	if err := m.ProbeOnce(context.Background()); err != nil {
		t.Fatalf("primary-only failure counted as an exit failure: %v", err)
	}
	if st := m.State(); st.FailStreak != 0 || st.FellBack {
		t.Fatalf("state = %+v, want no streak / no fallback", st)
	}

	// BOTH targets gated: a real failure, and the reason names both.
	both := &hostGateDialer{blocked: map[string]bool{"gstatic.invalid": true, "127.0.0.1": true}, inner: srvAddr}
	m2 := NewExitManager(both)
	m2.SetProbeURL("http://gstatic.invalid:18081/generate_204")
	if err := m2.ProbeOnce(context.Background()); err == nil {
		t.Fatal("both targets dead must be a probe failure")
	}
	if st := m2.State(); st.FailStreak != 1 || !strings.Contains(st.LastError, "备用探活目标") {
		t.Fatalf("state = %+v, want streak 1 and a dual-target reason", st)
	}
}

func TestV02510ProbeRunProbesImmediately(t *testing.T) {
	bad := &errDialer{}
	m := NewExitManager(bad)
	cfg := DefaultProfile()
	cfg.ExitKind = ExitSingBox
	cfg.ProbeInterval = 3600 // an hour: only the startup probe can fire
	cfg.ProbeFailures = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx, cfg)
	pollUntil(t, 5*time.Second, "startup probe to latch the fallback without waiting for the first tick", func() bool {
		return m.State().FellBack
	})
}

// --- Audit config-S3: the agent's on-disk document is healed too.

func TestV02510ApplyDefaultsHealsTakeoverAddr(t *testing.T) {
	cfg := NodeConfig{Profiles: []ProfileConfig{DefaultProfile()}}
	cfg.Profiles[0].TakeoverAddr = "127.0.0.1:15001"
	cfg.ApplyDefaults()
	if got := cfg.Profiles[0].TakeoverAddr; got != "0.0.0.0:15001" {
		t.Fatalf("on-disk takeover addr = %q, want the healed 0.0.0.0:15001", got)
	}
}
