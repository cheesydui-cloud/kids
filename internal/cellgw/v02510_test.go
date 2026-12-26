package cellgw

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// v0.25.10 regression tests. Until this version the takeover proxy
// counted ONLY connections whose upstream dial succeeded, and every
// earlier death — whitelist re-check, connection caps, target
// recovery, target resolution, dial — was a log.Printf in a child
// process whose log the panel cannot read. On the real node that
// made "takeover = 0" ambiguous between "nothing arrived" and
// "arrived and died at gate N", and two debugging rounds were spent
// on the wrong layer. These tests pin one counter + a kept reason
// per gate, the recent-events ring, and the probe reason surfacing.

// --- Event ring ------------------------------------------------------

func TestV02510EventLogRingKeepsLastTenInOrder(t *testing.T) {
	l := NewEventLog()
	for i := 1; i <= 13; i++ {
		l.Add("event %d", i)
	}
	evs := l.Snapshot()
	if len(evs) != eventLogCapacity {
		t.Fatalf("ring holds %d events, want capacity %d", len(evs), eventLogCapacity)
	}
	if evs[0].Text != "event 4" || evs[len(evs)-1].Text != "event 13" {
		t.Fatalf("ring order/content wrong: first=%q last=%q, want event 4 … event 13 (oldest first)",
			evs[0].Text, evs[len(evs)-1].Text)
	}
	for _, ev := range evs {
		if ev.Time <= 0 {
			t.Fatalf("event %q has no timestamp", ev.Text)
		}
	}
	// Nil log is silent, never a panic (unwired components rely on it).
	var nilLog *EventLog
	nilLog.Add("boom %d", 1)
	if got := nilLog.Snapshot(); got != nil {
		t.Fatalf("nil log snapshot = %v, want nil", got)
	}
	// Over-long reasons are truncated on a rune boundary.
	long := strings.Repeat("拒", 200)
	if got := truncateReason(long); len(got) > eventTextMax+len("…") || !strings.HasSuffix(got, "…") {
		t.Fatalf("truncateReason produced %d bytes, want <= cap + ellipsis", len(got))
	}
}

// --- Gate: whitelist re-check ----------------------------------------

func TestV02510WhitelistRefusalIsCountedWithReason(t *testing.T) {
	e, _, _ := testEngine() // whitelist 100.64.0.0/10
	p := NewProxy(e.cfg, e, func() ExitDialer { return NewDirectDialer() })
	p.originalPort = func(net.Conn) (int, error) { return 443, nil }

	p.handle(stubConn{remote: &net.TCPAddr{IP: net.ParseIP("8.8.8.8"), Port: 40000}})

	snap := e.Counters.Snapshot()
	if snap.TakeoverArrived != 1 {
		t.Fatalf("takeover_arrived = %d, want 1 (handle was entered)", snap.TakeoverArrived)
	}
	if snap.TakeoverRefusedSource != 1 {
		t.Fatalf("takeover_refused_source = %d, want 1", snap.TakeoverRefusedSource)
	}
	if !strings.Contains(snap.TakeoverLastSourceError, "8.8.8.8") {
		t.Fatalf("last source error = %q, want it to name the refused source", snap.TakeoverLastSourceError)
	}
	if snap.TakeoverConns != 0 || snap.TakeoverNoTarget != 0 || snap.TakeoverDialFails != 0 {
		t.Fatalf("other gates moved: %+v", snap)
	}
	evs := e.Events().Snapshot()
	if len(evs) != 1 || !strings.Contains(evs[0].Text, "白名单") {
		t.Fatalf("events = %v, want one whitelist refusal event", evs)
	}
}

// --- Gate: per-source connection cap ---------------------------------

// remoteConn wraps a real connection but reports a chosen remote
// address, so handle() sees the source IP the test wants while the
// byte stream stays a genuine socket.
type remoteConn struct {
	net.Conn
	remote net.Addr
}

func (c *remoteConn) RemoteAddr() net.Addr { return c.remote }

func TestV02510PerSourceCapRefusalIsCounted(t *testing.T) {
	e, _, _ := testEngine()
	cfg := e.cfg
	cfg.MaxConnsPerSource = 1
	p := NewProxy(cfg, e, func() ExitDialer { return NewDirectDialer() })
	p.originalPort = func(net.Conn) (int, error) { return 443, nil }

	src := net.ParseIP("100.64.7.9")
	if !p.acquireSource(src) { // occupy the single slot
		t.Fatal("pre-acquire failed")
	}
	defer p.releaseSource(src)

	p.handle(stubConn{remote: &net.TCPAddr{IP: src, Port: 40001}})

	snap := e.Counters.Snapshot()
	if snap.TakeoverRefusedLimit != 1 {
		t.Fatalf("takeover_refused_limit = %d, want 1", snap.TakeoverRefusedLimit)
	}
	if snap.TakeoverLastLimitError == "" {
		t.Fatal("last limit error is empty, want the refusal reason kept")
	}
}

// --- Gate: no recoverable target --------------------------------------

func TestV02510NoTargetRefusalIsCounted(t *testing.T) {
	e, _, _ := testEngine()
	p := NewProxy(e.cfg, e, func() ExitDialer { return NewDirectDialer() })
	p.originalPort = func(net.Conn) (int, error) { return 80, nil }

	// A genuine socket pair; the proxy side reports a whitelisted
	// source. The client sends a plain HTTP/1.0 request with no Host
	// header, and the association cache has nothing for the source:
	// no SNI, no Host, no guess — the no-target gate must fire.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	serverSide := <-accepted
	wrapped := &remoteConn{Conn: serverSide, remote: &net.TCPAddr{IP: clientIP, Port: 40002}}

	if _, err := client.Write([]byte("GET / HTTP/1.0\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	p.handle(wrapped)

	snap := e.Counters.Snapshot()
	if snap.TakeoverArrived != 1 || snap.TakeoverNoTarget != 1 {
		t.Fatalf("arrived=%d no_target=%d, want 1/1", snap.TakeoverArrived, snap.TakeoverNoTarget)
	}
	if !strings.Contains(snap.TakeoverLastNoTargetErr, "无 SNI/Host") {
		t.Fatalf("last no-target error = %q, want it to name the missing SNI/Host", snap.TakeoverLastNoTargetErr)
	}
}

// --- Gates: dial failure, then success --------------------------------

func TestV02510DialFailureAndSuccessAreCountedSeparately(t *testing.T) {
	pki := newTestPKI(t)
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
			go func(c net.Conn) { defer c.Close(); _, _ = io.Copy(c, c) }(c)
		}
	}()

	cfg := DefaultProfile()
	cfg.Domain = "gw.test"
	cfg.GatewayIP = "127.0.0.1"
	cfg.ClientCIDRs = []string{"127.0.0.0/8"}
	cfg.TakeoverAddr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	foreign := &fakeResolver{answers: map[string][]net.IP{
		"example.test": {net.ParseIP("93.184.216.34")},
	}}
	engine := NewEngine(cfg, RuleSets{}, &fakeResolver{answers: map[string][]net.IP{}}, foreign)

	// The exit is swappable so one proxy serves both halves.
	var exitMu sync.Mutex
	current := ExitDialer(errDialer{})
	proxy := NewProxy(cfg, engine, func() ExitDialer {
		exitMu.Lock()
		defer exitMu.Unlock()
		return current
	})
	proxy.originalPort = func(net.Conn) (int, error) { return targetPort, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = proxy.ListenAndServe(ctx) }()

	dialOnce := func() error {
		c, err := tls.Dial("tcp", cfg.TakeoverAddr, &tls.Config{ServerName: "example.test", InsecureSkipVerify: true}) //nolint:gosec // test endpoint
		if err != nil {
			return err
		}
		defer c.Close()
		if _, err := c.Write([]byte("ping")); err != nil {
			return err
		}
		buf := make([]byte, 4)
		_, err = io.ReadFull(c, buf)
		if err == nil && string(buf) != "ping" {
			err = fmt.Errorf("echo = %q, want ping", buf)
		}
		return err
	}
	// ListenAndServe runs in a goroutine; a dial that lands before
	// the bind is refused without the proxy ever seeing it. Retry
	// while the attempt provably never arrived — once it HAS arrived,
	// its outcome (success or the proxy killing it) is the result.
	dial := func() error {
		deadline := time.Now().Add(5 * time.Second)
		for {
			before := engine.Counters.Snapshot().TakeoverArrived
			err := dialOnce()
			if err == nil {
				return nil
			}
			if engine.Counters.Snapshot().TakeoverArrived == before && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; snapshot: %+v", what, engine.Counters.Snapshot())
	}

	// Dial failure: SNI resolves, the exit refuses every candidate.
	if err := dial(); err == nil {
		t.Fatal("dial through a dead exit succeeded, want failure")
	}
	waitFor("dial failure counted", func() bool {
		return engine.Counters.Snapshot().TakeoverDialFails == 1
	})
	snap := engine.Counters.Snapshot()
	if snap.TakeoverArrived != 1 || snap.TakeoverConns != 0 {
		t.Fatalf("after dead exit: arrived=%d success=%d, want 1/0", snap.TakeoverArrived, snap.TakeoverConns)
	}
	if !strings.Contains(snap.TakeoverLastDialError, "example.test") ||
		!strings.Contains(snap.TakeoverLastDialError, "err-exit") {
		t.Fatalf("last dial error = %q, want target + exit kind + raw error", snap.TakeoverLastDialError)
	}

	// Success: same road, working exit — only the success counter moves.
	exitMu.Lock()
	current = &mapDialer{to: fmt.Sprintf("127.0.0.1:%d", targetPort)}
	exitMu.Unlock()
	if err := dial(); err != nil {
		t.Fatalf("dial through working exit: %v", err)
	}
	waitFor("success counted", func() bool {
		return engine.Counters.Snapshot().TakeoverConns == 1
	})
	snap = engine.Counters.Snapshot()
	if snap.TakeoverArrived != 2 || snap.TakeoverDialFails != 1 {
		t.Fatalf("after success: arrived=%d dial_fails=%d, want 2/1", snap.TakeoverArrived, snap.TakeoverDialFails)
	}
}

// --- Probe: reason + target in state, fallback/restore events ---------

func TestV02510ProbeFailureReasonAndFallbackEvent(t *testing.T) {
	em := NewExitManager(errDialer{})
	em.SetProbeURL("https://probe.example.test/generate_204")
	ring := NewEventLog()
	em.SetEventLog(ring)

	if err := em.ProbeOnce(context.Background()); err == nil {
		t.Fatal("probe through errDialer succeeded, want failure")
	}
	em.noteFailure(1) // threshold 1: fall back immediately

	st := em.State()
	if !st.FellBack {
		t.Fatal("manager did not fall back after threshold failure")
	}
	if st.LastError == "" {
		t.Fatal("probe last_error is empty — the card would show 已回退 with no reason (the v0.25.10 complaint)")
	}
	if st.ProbeURL != "https://probe.example.test/generate_204" {
		t.Fatalf("probe_url = %q, want the configured target in the state", st.ProbeURL)
	}
	evs := ring.Snapshot()
	if len(evs) != 1 || !strings.Contains(evs[0].Text, "已回退直出") {
		t.Fatalf("events = %v, want one fallback event", evs)
	}

	em.Restore()
	evs = ring.Snapshot()
	if len(evs) != 2 || !strings.Contains(evs[1].Text, "恢复") {
		t.Fatalf("events after restore = %v, want a restore event appended", evs)
	}
	if em.State().FellBack {
		t.Fatal("state still fell_back after Restore")
	}
}

// --- Status plumbing ---------------------------------------------------

func TestV02510StatusCarriesEvents(t *testing.T) {
	dir := t.TempDir()
	prof := DefaultProfile()
	prof.Domain = "gw.test"
	prof.GatewayIP = "203.0.113.7"
	prof.ClientCIDRs = []string{"100.64.0.0/10"}
	prof.CertFile = filepath.Join(dir, "cert.pem")
	prof.KeyFile = filepath.Join(dir, "key.pem")
	cfg := NodeConfig{WorkDir: dir, Profiles: []ProfileConfig{prof}}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.engine.Events().Add("接管拒绝（白名单）：来源 8.8.8.8 不在白名单内")
	st := svc.Status()
	if len(st.Events) != 1 || !strings.Contains(st.Events[0].Text, "8.8.8.8") {
		t.Fatalf("status events = %v, want the recorded event shipped verbatim", st.Events)
	}
	// errDialer sanity for the dial/probe tests above: it must never
	// succeed, or both tests are vacuous.
	if _, err := (errDialer{}).DialContext(context.Background(), "tcp", "127.0.0.1:1"); err == nil {
		t.Fatal("errDialer unexpectedly dialed successfully")
	}
}
