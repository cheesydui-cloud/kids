package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"nft/internal/db"
	"nft/internal/wsproto"
)

// wsClientFrames runs a reader goroutine for a test agent connection and
// delivers every envelope on a channel, so tests can assert on frame
// timing (e.g. "no second frame while the first is unacked") without
// poisoning the connection with read deadlines.
func wsClientFrames(t *testing.T, c *websocket.Conn) chan wsproto.Envelope {
	t.Helper()
	ch := make(chan wsproto.Envelope, 16)
	go func() {
		for {
			_, b, err := c.Read(context.Background())
			if err != nil {
				return
			}
			var e wsproto.Envelope
			if err := json.Unmarshal(b, &e); err == nil {
				ch <- e
			}
		}
	}()
	return ch
}

func nextFrame(t *testing.T, ch chan wsproto.Envelope, want string) wsproto.Envelope {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-ch:
			if e.Type == want {
				return e
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s frame", want)
			return wsproto.Envelope{}
		}
	}
}

func ackApply(t *testing.T, c *websocket.Conn, frame wsproto.Envelope) {
	t.Helper()
	var ar wsproto.ApplyRuleset
	_ = json.Unmarshal(frame.Payload, &ar)
	p, _ := json.Marshal(wsproto.ApplyAck{Rev: ar.Rev, OK: true})
	sendJSON(t, c, wsproto.Envelope{Type: wsproto.TypeApplyAck, ID: frame.ID, Payload: p})
}

func helloAgent(t *testing.T, srv *httptest.Server, token, lastRev string) (*websocket.Conn, chan wsproto.Envelope) {
	t.Helper()
	c := dialWS(t, srv)
	ch := wsClientFrames(t, c)
	hp, _ := json.Marshal(wsproto.Hello{NodeToken: token, AgentVersion: "v1", OS: "linux", Arch: "amd64", LastAppliedRev: lastRev})
	sendJSON(t, c, wsproto.Envelope{Type: wsproto.TypeHello, ID: "h1", Payload: hp})
	nextFrame(t, ch, wsproto.TypeHelloAck)
	return c, ch
}

// C-1 (panel side): two dispatches to the same node must never overlap.
// The first dispatch's snapshot still contains a rule; the rule is then
// deleted and a second dispatch starts. Before the fix the second
// dispatch built and sent its snapshot while the first was still
// waiting for its ack, so the two applies raced on the agent. After the
// fix the second dispatch cannot even send until the first completes,
// and its snapshot is built afterwards (empty ruleset).
func TestDispatchToNodeSerializesPerNode(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	n, err := db.CreateNode(d, "edge-1", "https://panel.example.com", "tok-dispatch")
	if err != nil {
		t.Fatal(err)
	}
	ruleID, _ := createStandaloneRuleHop(t, d, n.ID, "tcp", 0, "203.0.113.50", 9300, sql.NullInt64{})

	srv := httptest.NewServer(http.HandlerFunc(s.Hub.ServeWS))
	t.Cleanup(srv.Close)

	// Report the current rev in hello so the connect reconcile does not
	// fire its own dispatch into the middle of this test.
	ruleHops, _ := db.ActiveRuleHopsForPush(d, n.ID)
	rev := computeRev(buildRules(d, ruleHops))
	c, ch := helloAgent(t, srv, "tok-dispatch", rev)

	d1 := make(chan error, 1)
	go func() { d1 <- s.dispatchToNode(n.ID) }()
	f1 := nextFrame(t, ch, wsproto.TypeApplyRuleset)
	var ar1 wsproto.ApplyRuleset
	_ = json.Unmarshal(f1.Payload, &ar1)
	if len(ar1.Rules) != 1 {
		t.Fatalf("first dispatch should carry the rule, got %d rules", len(ar1.Rules))
	}

	// Delete the rule, then start a second dispatch while the first is
	// still unacked.
	if _, err := db.DeleteRule(d, ruleID); err != nil {
		t.Fatal(err)
	}
	d2 := make(chan error, 1)
	go func() { d2 <- s.dispatchToNode(n.ID) }()

	// The second frame must NOT arrive while the first is in flight.
	select {
	case e := <-ch:
		t.Fatalf("second dispatch overlapped the first (frame %s sent while first apply unacked)", e.Type)
	case <-time.After(500 * time.Millisecond):
	}

	ackApply(t, c, f1)
	if err := <-d1; err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	f2 := nextFrame(t, ch, wsproto.TypeApplyRuleset)
	var ar2 wsproto.ApplyRuleset
	_ = json.Unmarshal(f2.Payload, &ar2)
	if len(ar2.Rules) != 0 {
		t.Fatalf("second dispatch should carry the post-delete empty ruleset, got %d rules", len(ar2.Rules))
	}
	ackApply(t, c, f2)
	if err := <-d2; err != nil {
		t.Fatalf("second dispatch: %v", err)
	}
}

// C-3 (panel side): a node may have only one upgrade in flight. A second
// SendUpgrade or DispatchUpgrade for the same node fails fast with a
// clear error instead of pushing a competing upgrade that shares the
// agent's .prev/pending rollback state.
func TestHubUpgradeSingleFlight(t *testing.T) {
	srv, hub, n := newHubTestServer(t)
	// newHubTestServer's node uses token "tok-good".
	c, ch := helloAgent(t, srv, "tok-good", "")
	u := wsproto.Upgrade{Version: "v9.9.9", SHA256: "deadbeef"}

	first := make(chan error, 1)
	go func() { first <- hub.SendUpgrade(n.ID, u) }()
	f1 := nextFrame(t, ch, wsproto.TypeUpgrade)

	second := make(chan error, 1)
	go func() { second <- hub.SendUpgrade(n.ID, u) }()
	select {
	case err := <-second:
		if err == nil {
			t.Fatal("second concurrent SendUpgrade should fail fast")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second concurrent SendUpgrade blocked instead of failing fast (no single-flight)")
	}
	if err := hub.DispatchUpgrade(n.ID, u); err == nil {
		t.Fatal("DispatchUpgrade during an in-flight upgrade should fail fast")
	}
	// Still exactly one upgrade frame on the wire.
	select {
	case e := <-ch:
		t.Fatalf("unexpected extra frame while upgrade in flight: %s", e.Type)
	case <-time.After(300 * time.Millisecond):
	}

	ackPayload, _ := json.Marshal(wsproto.UpgradeAck{OK: true})
	sendJSON(t, c, wsproto.Envelope{Type: wsproto.TypeUpgradeAck, ID: f1.ID, Payload: ackPayload})
	if err := <-first; err != nil {
		t.Fatalf("first SendUpgrade: %v", err)
	}

	// The slot is free again after the ack.
	third := make(chan error, 1)
	go func() { third <- hub.SendUpgrade(n.ID, u) }()
	f3 := nextFrame(t, ch, wsproto.TypeUpgrade)
	sendJSON(t, c, wsproto.Envelope{Type: wsproto.TypeUpgradeAck, ID: f3.ID, Payload: ackPayload})
	if err := <-third; err != nil {
		t.Fatalf("SendUpgrade after first completed: %v", err)
	}
}

// C-S3①: when a reconnect displaces the old connection, the old
// connection's unregister must not stamp the node offline — the new
// connection is live. Before the fix unregisterConn marked the node
// offline unconditionally, producing a bogus offline window of about
// one ping cycle. This drives unregisterConn directly (the seam where
// the stamp happens) so the assertion does not depend on goroutine
// timing between the old conn's teardown and the new conn's hello.
func TestHubDisplacedConnUnregisterKeepsNodeOnline(t *testing.T) {
	srv, hub, n := newHubTestServer(t)
	c1 := dialWS(t, srv)
	hp, _ := json.Marshal(wsproto.Hello{NodeToken: "tok-good", AgentVersion: "v1", OS: "linux", Arch: "amd64"})
	sendJSON(t, c1, wsproto.Envelope{Type: wsproto.TypeHello, ID: "1", Payload: hp})
	_ = recvEnvelope(t, c1)

	hub.mu.RLock()
	ac1 := hub.conns[n.ID]
	hub.mu.RUnlock()
	if ac1 == nil {
		t.Fatal("first connection not registered")
	}

	// A newer connection registers for the same node, displacing ac1.
	ac2 := &agentConn{
		nodeID:  n.ID,
		closed:  make(chan struct{}),
		pending: make(map[string]chan json.RawMessage),
	}
	hub.registerConn(ac2)
	if err := db.MarkNodeOnline(hub.DB, n.ID, "v1", "", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}

	// The displaced connection's deferred unregister runs now (in the
	// real flow it fires when ac1's ServeWS notices the close). It must
	// not stamp the node offline: ac2 is the live connection.
	hub.unregisterConn(ac1)
	node, err := db.GetNode(hub.DB, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if node.Online != 1 {
		t.Fatal("displaced connection's unregister stamped the node offline while the new connection is live")
	}

	// Control: unregistering the CURRENT connection does stamp offline.
	hub.unregisterConn(ac2)
	node, err = db.GetNode(hub.DB, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if node.Online != 0 {
		t.Fatal("current connection's unregister should stamp the node offline")
	}
}

// C-4: two concurrent panel self-update starts must not both pass the
// "already running" check and double-start the upgrade. The whole
// check → fetch → write-running → start sequence is serialized.
func TestPanelUpdateConcurrentStartSingleFlight(t *testing.T) {
	prevDir := panelUpdateDir
	panelUpdateDir = t.TempDir()
	t.Cleanup(func() { panelUpdateDir = prevDir })

	var fetchEntries atomic.Int32
	bothIn := make(chan struct{})
	prevFetch := fetchLatestReleaseFn
	fetchLatestReleaseFn = func() (*githubReleaseInfo, error) {
		if fetchEntries.Add(1) == 2 {
			close(bothIn)
		}
		// Hold the fetch open until a second request joins (the race
		// window) or a grace period passes (serialized fixed code only
		// ever sends one request through here at a time).
		select {
		case <-bothIn:
		case <-time.After(600 * time.Millisecond):
		}
		return &githubReleaseInfo{Tag: "v9.9.9"}, nil
	}
	t.Cleanup(func() { fetchLatestReleaseFn = prevFetch })

	var starts atomic.Int32
	prevStart := startPanelUpgradeFn
	startPanelUpgradeFn = func(target, current string) error {
		starts.Add(1)
		return nil
	}
	t.Cleanup(func() { startPanelUpgradeFn = prevStart })

	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)

	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := newTestRequest("POST", "/api/settings/update", bytes.NewReader(nil))
			req.AddCookie(admin)
			rec := httptest.NewRecorder()
			s.Router().ServeHTTP(rec, req)
			codes <- rec.Code
		}()
	}
	wg.Wait()
	close(codes)
	var ok, conflict int
	for code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			t.Fatalf("unexpected status %d", code)
		}
	}
	if starts.Load() != 1 {
		t.Fatalf("upgrade started %d times, want exactly 1", starts.Load())
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("responses ok=%d conflict=%d, want 1 each", ok, conflict)
	}
}
