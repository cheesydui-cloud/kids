package server

// Batch v0.26.3-1a regression tests: H1 (seg alert nil panic), M3 (fast
// chain probe must not serialize 10s timeouts), M5 (settings save must
// validate before writing), N-A1 (seg_quality read-modify-write race),
// L-A2 (engine in-memory maps must be pruned).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"nft/internal/db"
	"nft/internal/nft"
	"nft/internal/wsproto"
)

// --- H1: unsampled segment + offline endpoint -> q == nil -> fire branch ---

func TestSegAlertScanFireWithNilQuality(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	n, err := db.CreateNode(d, "down-node", "https://p", "tok-down")
	if err != nil {
		t.Fatal(err)
	}
	n.Disabled = true // endpoint down: segScoreOf grades the segment down with q == nil
	nodes := map[int64]*db.Node{n.ID: n}
	key := segRef{From: n.ID, To: 0, Target: "9.9.9.9:8443"}
	deployed := map[segRef]bool{key: true}
	cfg := autoswitchConfig{SegAlertEnabled: true, SegAlertCycles: 1, SegAlertCooldownS: 3600}
	// Must not panic (pre-fix: nil dereference on q.FailRate in the fire
	// branch killed the whole engine goroutine).
	s.segAlertScan(cfg, time.Now().Unix(), nodes, deployed, map[segRef][]int64{})
	rt := s.asw()
	rt.mu.Lock()
	st := rt.segAlerts[key]
	rt.mu.Unlock()
	if st == nil || !st.alerted {
		t.Fatalf("seg alert state = %+v, want alerted latch set", st)
	}
}

// --- M5: a rejected save must not have flipped the master switch ---

func TestSaveAutoswitchSettingsInvalidLeavesEnabledUntouched(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	on := true
	bad := 5 // probe interval minimum is 15
	if err := s.saveAutoswitchSettings(&autoswitchSettingsIn{Enabled: &on, IntervalS: &bad}); err == nil {
		t.Fatal("out-of-range interval accepted")
	}
	if s.autoswitchCfg().Enabled {
		t.Fatal("master switch flipped even though the save was rejected")
	}
	interval := 45
	if err := s.saveAutoswitchSettings(&autoswitchSettingsIn{IntervalS: &interval}); err != nil {
		t.Fatal(err)
	}
	if got := s.autoswitchCfg().IntervalS; got != 45 {
		t.Fatalf("interval after valid save = %d, want 45", got)
	}
}

// --- N-A1: concurrent samples on one segment must not lose updates ---

func TestApplySegSampleConcurrentNoLostUpdates(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	key := segRef{From: 9101, To: 9102}
	const workers = 8
	const perWorker = 50
	var wg sync.WaitGroup
	now := time.Now().Unix()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				s.applySegSample(key, true, 10, now)
			}
		}()
	}
	wg.Wait()
	q, err := db.GetSegQuality(d, key.From, key.To, key.Target)
	if err != nil {
		t.Fatal(err)
	}
	if q == nil || q.Samples != workers*perWorker {
		got := -1
		if q != nil {
			got = q.Samples
		}
		t.Fatalf("samples = %d, want %d (lost updates under concurrency)", got, workers*perWorker)
	}
}

// --- L-A2: one engine cycle prunes state for groups/segments that are gone ---

func TestAswCyclePrunesStaleRuntimeState(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	rt := s.asw()
	staleSeg := segRef{From: 9201, To: 9202}
	rt.mu.Lock()
	rt.windows[staleSeg] = &segWindow{}
	rt.groups[9203] = &aswGroupState{}
	rt.locks[9203] = &sync.Mutex{}
	rt.retestAt[9203] = 123
	rt.groupAlertAt[9203] = 123
	rt.alerted["nocand:9203"] = true
	rt.mu.Unlock()

	cfg := autoswitchConfig{Enabled: false, IntervalS: 30, SegAlertEnabled: false, SegAlertCycles: 3, SegAlertCooldownS: 3600}
	s.aswCycle(cfg, time.Now().Unix())

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if _, ok := rt.windows[staleSeg]; ok {
		t.Fatal("stale segment window not pruned")
	}
	if _, ok := rt.groups[9203]; ok {
		t.Fatal("stale group state not pruned")
	}
	if _, ok := rt.locks[9203]; ok {
		t.Fatal("stale group lock not pruned")
	}
	if _, ok := rt.retestAt[9203]; ok {
		t.Fatal("stale retest stamp not pruned")
	}
	if _, ok := rt.groupAlertAt[9203]; ok {
		t.Fatal("stale group alert stamp not pruned")
	}
	if _, ok := rt.alerted["nocand:9203"]; ok {
		t.Fatal("stale alerted latch not pruned")
	}
}

// --- N-A2: an automatic switch decided from a stale snapshot must
// refuse when the rule's chain was hand-edited in between ---

func TestSwitchAbortsWhenChainEditedAfterDecision(t *testing.T) {
	f := buildLGFixture(t)
	f.s.Dispatcher.SendLocal = func(rules []nft.Rule) (string, error) { return "", nil }
	// The human edits the chain (now running via B) after the engine
	// took its snapshot of the active candidate (via A).
	if _, err := f.s.DB.Exec(`UPDATE rules SET via_node_ids='[`+strconv.FormatInt(f.b.ID, 10)+`]' WHERE id=?`, f.rule.ID); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.switchChain(f.groupID, f.chainB, switchOpts{
		reason: "quality", actor: "system", expectActiveVias: []int64{f.a.ID},
	})
	if !errors.Is(err, errSwitchStaleChain) {
		t.Fatalf("switch err = %v, want errSwitchStaleChain", err)
	}
	// The manual edit and the group's active pointer are untouched.
	r := f.reloadRule(t)
	if !db.ViasEqual(r.ViaNodeIDs, []int64{f.b.ID}) {
		t.Fatalf("rule vias = %v, want the manual edit [%d] preserved", r.ViaNodeIDs, f.b.ID)
	}
	g, _ := db.GetLineGroup(f.s.DB, f.groupID)
	if g.ActiveChain != f.chainA {
		t.Fatalf("active chain = %d, want unchanged %d", g.ActiveChain, f.chainA)
	}
	if n, _ := db.CountSwitchesSince(f.s.DB, 0); n != 0 {
		t.Fatalf("switch log rows = %d, want 0 after refused switch", n)
	}
	// A snapshot that still matches the live chain executes normally.
	res, err := f.s.switchChain(f.groupID, f.chainB, switchOpts{
		reason: "quality", actor: "system", bypassRate: true, expectActiveVias: []int64{f.b.ID},
	})
	if err != nil || res != "applied" {
		t.Fatalf("matching-snapshot switch: res=%q err=%v", res, err)
	}
}

// --- M3: a chain whose agents never answer probes must finish one fast
// probe round in far less than hops x the 10s probe timeout ---

// connectSilentAgent attaches an agent that hellos and then never acks
// any frame, so every probe to it runs into its timeout.
func connectSilentAgent(t *testing.T, s *Server, token string) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(s.Hub.ServeWS))
	t.Cleanup(ts.Close)
	c := dialWS(t, ts)
	hp, _ := json.Marshal(wsproto.Hello{NodeToken: token, AgentVersion: "test", OS: "linux", Arch: "amd64"})
	sendJSON(t, c, wsproto.Envelope{Type: wsproto.TypeHello, ID: "hello", Payload: hp})
	env := recvEnvelope(t, c)
	if env.Type != wsproto.TypeHelloAck {
		t.Fatalf("hello not acked: %s", env.Type)
	}
	go func() {
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	_ = websocket.MessageText
}

func TestProbeActiveChainUnresponsiveHopsAreConcurrent(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	const hops = 4
	nodeIDs := make([]int64, hops)
	for i := 0; i < hops; i++ {
		n, err := db.CreateNode(d, fmt.Sprintf("silent-%d", i), "https://p", fmt.Sprintf("tok-silent-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		nodeIDs[i] = n.ID
		connectSilentAgent(t, s, fmt.Sprintf("tok-silent-%d", i))
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, id := range nodeIDs {
		for !s.Hub.IsOnline(id) {
			if time.Now().After(deadline) {
				t.Fatalf("node %d never came online", id)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	res, err := d.Exec(`INSERT INTO rules(node_id, name, proto, exit_host, exit_port, created_at)
		VALUES (?,?,?,?,?,?)`, nodeIDs[0], "m3-rule", "tcp", "9.9.9.9", 8443, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	rid, _ := res.LastInsertId()
	for i, nid := range nodeIDs {
		if _, err := d.Exec(`INSERT INTO rule_hops(rule_id, position, node_id, proto, listen_port, target_host, target_port, via_node_id)
			VALUES (?,?,?,?,?,?,?,?)`, rid, i, nid, "tcp", 23100+i, "9.9.9.9", 8443, nid); err != nil {
			t.Fatal(err)
		}
	}
	r := &db.Rule{ID: rid, NodeID: nodeIDs[0], Proto: "tcp", ExitHost: "9.9.9.9", ExitPort: 8443}
	start := time.Now()
	covered, allOK := s.probeActiveChain(r)
	elapsed := time.Since(start)
	if allOK {
		t.Fatal("allOK = true, want false (no agent ever answers)")
	}
	if len(covered) != hops {
		t.Fatalf("covered = %d segments, want %d", len(covered), hops)
	}
	// Serial probing would take hops*10s = 40s. Concurrent probing with a
	// short per-hop timeout must land far below half of that.
	if elapsed > 20*time.Second {
		t.Fatalf("one fast-probe round took %v, want far below %v (serial)", elapsed, hops*10*time.Second)
	}
	t.Logf("fast-probe round over %d unresponsive hops took %v", hops, elapsed)
}
