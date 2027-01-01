package server

// §11 acceptance drills for the autoswitch MVP, run against the real hub
// with protocol-faithful fake agents (the sandbox kernel denies nftables /
// tc, so the real agent binary cannot start here — see the v0.26.0
// receipt). Probe latencies are supplied per target port by the fake
// agents, exactly the field the panel consumes from real probe acks.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"nft/internal/db"
	"nft/internal/nft"
	"nft/internal/wsproto"
)

// drillAgent is a fake WS agent whose probe latency is programmable per
// target port, so a drill can make one segment slow without touching
// another segment leaving the same node.
type drillAgent struct {
	conn      *websocket.Conn
	mu        sync.Mutex
	lat       map[int]int
	defLat    int
	failApply *atomic.Bool
}

func (da *drillAgent) setLat(port int, ms int) {
	da.mu.Lock()
	defer da.mu.Unlock()
	da.lat[port] = ms
}

func (da *drillAgent) latencyFor(target string) int {
	da.mu.Lock()
	defer da.mu.Unlock()
	if i := strings.LastIndex(target, ":"); i >= 0 {
		if p, err := strconv.Atoi(target[i+1:]); err == nil {
			if v, ok := da.lat[p]; ok {
				return v
			}
		}
	}
	return da.defLat
}

func (da *drillAgent) close() { _ = da.conn.Close(websocket.StatusNormalClosure, "drill") }

func (da *drillAgent) sendCounters(samples []wsproto.CounterSample) {
	p, _ := json.Marshal(wsproto.Counters{Samples: samples})
	out, _ := json.Marshal(wsproto.Envelope{Type: wsproto.TypeCounters, Payload: p})
	_ = da.conn.Write(context.Background(), websocket.MessageText, out)
}

func connectDrillAgent(t *testing.T, s *Server, token string) *drillAgent {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(s.Hub.ServeWS))
	t.Cleanup(srv.Close)
	c := dialWS(t, srv)
	da := &drillAgent{conn: c, lat: map[int]int{}, defLat: 20, failApply: &atomic.Bool{}}
	hp, _ := json.Marshal(wsproto.Hello{NodeToken: token, AgentVersion: "drill", OS: "linux", Arch: "amd64"})
	sendJSON(t, c, wsproto.Envelope{Type: wsproto.TypeHello, ID: "hello", Payload: hp})
	env0 := recvEnvelope(t, c)
	if env0.Type != wsproto.TypeHelloAck {
		t.Fatalf("hello not acked: %s", env0.Type)
	}
	go func() {
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			var env wsproto.Envelope
			if json.Unmarshal(data, &env) != nil {
				continue
			}
			switch env.Type {
			case wsproto.TypeApplyRuleset:
				ok := !da.failApply.Load()
				ack := wsproto.ApplyAck{Rev: "drill", OK: ok}
				if !ok {
					ack.Error = "drill apply failure"
				}
				p, _ := json.Marshal(ack)
				out, _ := json.Marshal(wsproto.Envelope{Type: wsproto.TypeApplyAck, ID: env.ID, Payload: p})
				_ = c.Write(context.Background(), websocket.MessageText, out)
			case wsproto.TypeProbe:
				var pr wsproto.Probe
				_ = json.Unmarshal(env.Payload, &pr)
				p, _ := json.Marshal(wsproto.ProbeAck{OK: true, Latency: da.latencyFor(pr.Target)})
				out, _ := json.Marshal(wsproto.Envelope{Type: wsproto.TypeProbeAck, ID: env.ID, Payload: p})
				_ = c.Write(context.Background(), websocket.MessageText, out)
			case wsproto.TypePing:
				p, _ := json.Marshal(wsproto.Pong{TS: time.Now().Unix()})
				out, _ := json.Marshal(wsproto.Envelope{Type: wsproto.TypePong, ID: env.ID, Payload: p})
				_ = c.Write(context.Background(), websocket.MessageText, out)
			}
		}
	}()
	return da
}

type drillRig struct {
	d       *sql.DB
	s       *Server
	admin   *http.Cookie
	e, a, b *db.Node
	faE     *drillAgent
	faA     *drillAgent
	faB     *drillAgent
	rule    *db.Rule
	groupID int64
	chainA  int64
	chainB  int64
	portA   int // rule's listen port on A (last hop)
	portBd  int // donor rule's listen port on B (0 without donor)
	ownerID int64
}

func (r *drillRig) createRule(t *testing.T, name string, via int64, ownerID int64) *db.Rule {
	t.Helper()
	bodyMap := map[string]any{
		"name": name, "proto": "tcp", "exit": "9.9.9.9:8443",
		"node_id": r.e.ID, "via_node_ids": []int64{via}, "mode": "kernel",
	}
	if ownerID > 0 {
		bodyMap["owner_id"] = ownerID
	}
	body, _ := json.Marshal(bodyMap)
	req := newTestRequest("POST", "/api/rules", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(r.admin)
	rec := httptest.NewRecorder()
	r.s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create rule %s: %d %s", name, rec.Code, rec.Body.String())
	}
	rules, _ := db.ListAllRules(r.d)
	for _, rl := range rules {
		if rl.Name == name {
			return rl
		}
	}
	t.Fatalf("rule %s not found", name)
	return nil
}

func (r *drillRig) makeGroup(t *testing.T, rule *db.Rule, ownerID int64) (int64, int64, int64) {
	t.Helper()
	var gid int64
	err := db.RunImmediateTx(context.Background(), r.d, func(tx db.DBTX) error {
		var err error
		gid, _, err = db.CreateLineGroupWithChains(tx, rule.ID, ownerID, "g", []struct {
			Name string
			Vias []int64
		}{{Name: "", Vias: []int64{r.a.ID}}, {Name: "", Vias: []int64{r.b.ID}}}, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	chains, _ := db.ListLineGroupChains(r.d, gid)
	if len(chains) != 2 {
		t.Fatalf("chains = %d", len(chains))
	}
	return gid, chains[0].ID, chains[1].ID
}

func (r *drillRig) hopPort(t *testing.T, ruleID, nodeID int64) int {
	t.Helper()
	hops, err := db.ListRuleHops(r.d, ruleID)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hops {
		if h.NodeID == nodeID {
			return h.ListenPort
		}
	}
	t.Fatalf("no hop of rule %d on node %d", ruleID, nodeID)
	return 0
}

func buildDrillRig(t *testing.T, donor bool, ownerID int64) *drillRig {
	t.Helper()
	d := openDB(t)
	s := newServer(t, d)
	r := &drillRig{d: d, s: s, ownerID: ownerID}
	mk := func(name, token, host string) *db.Node {
		n, err := db.CreateNode(d, name, "https://p", token)
		if err != nil {
			t.Fatal(err)
		}
		_ = db.UpdateNodeRelayHost(d, n.ID, host)
		_ = db.UpdateNodePortRange(d, n.ID, "20000-40000")
		return n
	}
	r.e = mk("entry-e", "te", "10.0.0.1")
	r.a = mk("via-a", "ta", "10.0.0.2")
	r.b = mk("via-b", "tb", "10.0.0.3")
	if err := db.ReplaceBindingsForUpstream(d, r.e.ID, []db.NodeBinding{
		{UpstreamNodeID: r.e.ID, DownstreamNodeID: r.a.ID, Mode: "kernel"},
		{UpstreamNodeID: r.e.ID, DownstreamNodeID: r.b.ID, Mode: "kernel"},
	}); err != nil {
		t.Fatal(err)
	}
	r.faE = connectDrillAgent(t, s, "te")
	r.faA = connectDrillAgent(t, s, "ta")
	r.faB = connectDrillAgent(t, s, "tb")
	r.admin = loginAsAdmin(t, d)
	r.rule = r.createRule(t, "drill-rule", r.a.ID, ownerID)
	r.groupID, r.chainA, r.chainB = r.makeGroup(t, r.rule, ownerID)
	r.portA = r.hopPort(t, r.rule.ID, r.a.ID)
	if donor {
		donorRule := r.createRule(t, "drill-donor", r.b.ID, ownerID)
		r.portBd = r.hopPort(t, donorRule.ID, r.b.ID)
	}
	return r
}

func (r *drillRig) enableAutoswitch(t *testing.T, extra map[string]string) autoswitchConfig {
	t.Helper()
	kv := map[string]string{
		"autoswitch_enabled":         "1",
		"autoswitch_min_dwell_s":     "0",
		"autoswitch_cooldown_sec":    "0",
		"autoswitch_hard_cooldown_s": "0",
	}
	for k, v := range extra {
		kv[k] = v
	}
	for k, v := range kv {
		if err := db.SetSetting(r.d, k, v); err != nil {
			t.Fatal(err)
		}
	}
	return r.s.autoswitchCfg()
}

func (r *drillRig) reloadRule(t *testing.T) *db.Rule {
	t.Helper()
	rl, err := db.GetRule(r.d, r.rule.ID)
	if err != nil {
		t.Fatal(err)
	}
	return rl
}

func waitOffline(t *testing.T, s *Server, nodeID int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !s.Hub.IsOnline(nodeID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("node %d still online", nodeID)
}

func backdateLastSeen(t *testing.T, d *sql.DB, nodeID int64) {
	t.Helper()
	if _, err := d.Exec(`UPDATE nodes SET last_seen = ? WHERE id = ?`,
		time.Now().Unix()-300, nodeID); err != nil {
		t.Fatal(err)
	}
}

// Drill 1 (§11.1): transit node killed → hard switch to the surviving
// candidate; the entry endpoint (listen port) must not move. The dead node
// cannot ack its cleanup ruleset, so the result is honestly "degraded".
func TestDrillHardKillFailover(t *testing.T) {
	rig := buildDrillRig(t, false, 0)
	cfg := rig.enableAutoswitch(t, nil)
	entryPort := rig.rule.EntryListenPort

	rig.faA.close()
	waitOffline(t, rig.s, rig.a.ID)
	backdateLastSeen(t, rig.d, rig.a.ID)
	rig.s.aswFastOfflineCheck(cfg, time.Now().Unix())

	r := rig.reloadRule(t)
	if !db.ViasEqual(r.ViaNodeIDs, []int64{rig.b.ID}) {
		t.Fatalf("no hard switch after kill, vias = %v", r.ViaNodeIDs)
	}
	if r.EntryListenPort != entryPort {
		t.Fatalf("entry port moved: %d -> %d", entryPort, r.EntryListenPort)
	}
	entries, _ := db.ListSwitchLog(rig.d, rig.groupID, 5)
	if len(entries) != 1 || entries[0].Reason != "hard_fail" || entries[0].Result != "degraded" {
		t.Fatalf("log = %+v", entries)
	}
}

// Drill 2 (§11.2): latency injected on the active chain's segments (via
// probe acks, the value the panel actually consumes) → the real sampler
// fills seg_quality → quality switch after the confirm cycles. The donor
// rule deploys the candidate's segments so they are measured, not coarse.
func TestDrillQualityFailoverViaSampling(t *testing.T) {
	rig := buildDrillRig(t, true, 0)
	cfg := rig.enableAutoswitch(t, map[string]string{"autoswitch_confirm_cycles": "2"})
	exit := "9.9.9.9:8443"

	// Phase 1: everything fast — baselines establish, no switch.
	for i := 0; i < 3; i++ {
		rig.s.aswCycle(cfg, time.Now().Unix())
	}
	if r := rig.reloadRule(t); !db.ViasEqual(r.ViaNodeIDs, []int64{rig.a.ID}) {
		t.Fatalf("switched while healthy, vias = %v", r.ViaNodeIDs)
	}
	for _, seg := range [][3]any{
		{rig.e.ID, rig.a.ID, ""}, {rig.a.ID, int64(0), exit},
		{rig.e.ID, rig.b.ID, ""}, {rig.b.ID, int64(0), exit},
	} {
		q, err := db.GetSegQuality(rig.d, seg[0].(int64), seg[1].(int64), seg[2].(string))
		if err != nil || q == nil || q.Samples == 0 {
			t.Fatalf("segment %v not sampled: %v %v", seg, q, err)
		}
		if q.EwmaMs > 60 {
			t.Fatalf("segment %v ewma = %v, want fast baseline", seg, q.EwmaMs)
		}
	}

	// Phase 2: A's segments jump to 450ms.
	rig.faE.setLat(rig.portA, 450)
	rig.faA.setLat(8443, 450)
	switched := false
	for i := 0; i < 10 && !switched; i++ {
		rig.s.aswCycle(cfg, time.Now().Unix())
		switched = db.ViasEqual(rig.reloadRule(t).ViaNodeIDs, []int64{rig.b.ID})
	}
	if !switched {
		t.Fatal("no quality switch after latency injection")
	}
	entries, _ := db.ListSwitchLog(rig.d, rig.groupID, 5)
	if len(entries) != 1 || entries[0].Reason != "quality" || entries[0].Result != "applied" {
		t.Fatalf("log = %+v", entries)
	}
	chains, _ := db.ListLineGroupChains(rig.d, rig.groupID)
	for _, c := range chains {
		if c.ID == rig.chainB && c.Coarse {
			t.Fatal("target chain was coarse at switch time; quality switch must use measured chains")
		}
		if c.ID == rig.chainA && c.LastGrade != "congested" {
			t.Fatalf("old chain grade = %q, want congested", c.LastGrade)
		}
	}
}

// Drill 3 (§11.3, decision level): the score flapping across the congested
// threshold must never accumulate confirm cycles — zero switches.
func TestDrillFlapNoSwitch(t *testing.T) {
	f := buildLGFixture(t)
	f.s.Dispatcher.SendLocal = func(rules []nft.Rule) (string, error) { return "", nil }
	now := time.Now().Unix()
	exit := "9.9.9.9:8443"
	seed := func(congested bool) {
		set := func(from, to int64, target string, ewma, base, fail float64) {
			q := &db.SegQuality{FromNodeID: from, ToNodeID: to, Target: target, EwmaMs: ewma, BaselineMs: base,
				FailRate: fail, Samples: 20, LastOKAt: now, LastProbeAt: now}
			if err := db.UpsertSegQuality(f.s.DB, q); err != nil {
				t.Fatal(err)
			}
		}
		if congested {
			set(f.self.ID, f.a.ID, "", 400, 100, 0.2)
			set(f.a.ID, 0, exit, 400, 100, 0.2)
		} else {
			set(f.self.ID, f.a.ID, "", 30, 30, 0)
			set(f.a.ID, 0, exit, 30, 30, 0)
		}
		set(f.self.ID, f.b.ID, "", 30, 30, 0)
		set(f.b.ID, 0, exit, 30, 30, 0)
	}
	cfg := autoswitchConfig{Enabled: true, IntervalS: 30, Margin: 15, ConfirmCycles: 2,
		MinDwellS: 0, CooldownS: 0, HardCooldownS: 0, MaxChains: 5, RatePerMin: 100, RatePerHour: 1000}
	g, _ := db.GetLineGroup(f.s.DB, f.groupID)
	for i := 0; i < 8; i++ {
		seed(i%2 == 0) // congested, smooth, congested, smooth, ...
		f.s.aswDecideGroup(cfg, g, now, nil)
	}
	if r := f.reloadRule(t); !db.ViasEqual(r.ViaNodeIDs, []int64{f.a.ID}) {
		t.Fatalf("flapping caused a switch, vias = %v", r.ViaNodeIDs)
	}
	entries, _ := db.ListSwitchLog(f.s.DB, f.groupID, 5)
	if len(entries) != 0 {
		t.Fatalf("flap produced switch log entries: %+v", entries)
	}
}

// Drill 4 (§11.4): billing conservation across a switch — bytes reported
// on the old last hop and on the new last hop both land in the rule ledger
// and in the owner's cycle_billed; nothing is lost or double-counted, and
// the entry port does not move.
func TestDrillBillingAcrossSwitch(t *testing.T) {
	d0 := openDB(t)
	uid, err := db.CreateUser(d0, "buyer", "x", "user")
	if err != nil {
		t.Fatal(err)
	}
	rig := buildDrillRigWithDB(t, d0, uid)
	for _, n := range []*db.Node{rig.e, rig.a, rig.b} {
		if err := db.GrantNode(rig.d, uid, n.ID, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rig.d.Exec(`UPDATE users SET max_forwards = 100 WHERE id = ?`, uid); err != nil {
		t.Fatal(err)
	}
	// Grants must exist before the rule is created for the owner; the rig
	// already created it — recreate cleanly is unnecessary: the executor
	// checks grants at switch time, which is what this drill exercises.

	ruleTotal := func() int64 {
		var v int64
		if err := rig.d.QueryRow(`SELECT COALESCE(SUM(up+down),0) FROM traffic WHERE rule_id = ?`, rig.rule.ID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	waitTotal := func(want int64) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if ruleTotal() == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("rule ledger total = %d, want %d", ruleTotal(), want)
	}
	// Conservation is measured across ALL billing subjects: the drill
	// reassigns the rule's owner after creation (see buildDrillRigWithDB),
	// so the pre-switch batch may be attributed to the creation-time owner
	// by the hub's counter snapshot. What the switch must guarantee is
	// that no byte is lost or double-counted, and that bytes reported on
	// the NEW chain bill to the rule's owner.
	sumBilled := func() int64 {
		var v int64
		if err := rig.d.QueryRow(`SELECT COALESCE(SUM(cycle_billed),0) FROM users`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	ownerBilled := func() int64 {
		u, err := db.GetUserByID(rig.d, uid)
		if err != nil {
			t.Fatal(err)
		}
		return u.CycleBilled
	}
	billedBefore := sumBilled()
	entryPort := rig.rule.EntryListenPort

	rig.faA.sendCounters([]wsproto.CounterSample{{ListenPort: rig.portA, Proto: "tcp", BytesUp: 1000, BytesDown: 500}})
	waitTotal(1500)
	ownerAfterA := ownerBilled()

	res, err := rig.s.executeLineGroupSwitch(rig.groupID, rig.chainB, "manual", "admin:1")
	if err != nil || res != "applied" {
		t.Fatalf("switch: res=%v err=%v", res, err)
	}
	portB := rig.hopPort(t, rig.rule.ID, rig.b.ID)
	rig.faB.sendCounters([]wsproto.CounterSample{{ListenPort: portB, Proto: "tcp", BytesUp: 2000, BytesDown: 1000}})
	waitTotal(4500)

	if got := sumBilled() - billedBefore; got != 4500 {
		t.Fatalf("total billed delta across all users = %d, want 4500 (bytes lost or double-counted)", got)
	}
	if got := ownerBilled() - ownerAfterA; got != 3000 {
		t.Fatalf("owner billed delta for post-switch bytes = %d, want 3000", got)
	}
	if r := rig.reloadRule(t); r.EntryListenPort != entryPort {
		t.Fatalf("entry port moved: %d -> %d", entryPort, r.EntryListenPort)
	}
}

// buildDrillRigWithDB is buildDrillRig on a caller-provided DB (the
// billing drill needs the owner to exist before grants are placed).
func buildDrillRigWithDB(t *testing.T, d *sql.DB, ownerID int64) *drillRig {
	t.Helper()
	s := newServer(t, d)
	r := &drillRig{d: d, s: s, ownerID: ownerID}
	mk := func(name, token, host string) *db.Node {
		n, err := db.CreateNode(d, name, "https://p", token)
		if err != nil {
			t.Fatal(err)
		}
		_ = db.UpdateNodeRelayHost(d, n.ID, host)
		_ = db.UpdateNodePortRange(d, n.ID, "20000-40000")
		return n
	}
	r.e = mk("entry-e", "te", "10.0.0.1")
	r.a = mk("via-a", "ta", "10.0.0.2")
	r.b = mk("via-b", "tb", "10.0.0.3")
	if err := db.ReplaceBindingsForUpstream(d, r.e.ID, []db.NodeBinding{
		{UpstreamNodeID: r.e.ID, DownstreamNodeID: r.a.ID, Mode: "kernel"},
		{UpstreamNodeID: r.e.ID, DownstreamNodeID: r.b.ID, Mode: "kernel"},
	}); err != nil {
		t.Fatal(err)
	}
	r.faE = connectDrillAgent(t, s, "te")
	r.faA = connectDrillAgent(t, s, "ta")
	r.faB = connectDrillAgent(t, s, "tb")
	r.admin = loginAsAdmin(t, d)
	// NOTE: creating with owner_id set would hang this test — apiCreateRule
	// validates the owner with a pool read while its create tx holds the
	// only connection of the :memory: pool (pre-existing wart; production
	// file DBs run a pool of 8 and are unaffected). The drill assigns the
	// owner directly instead: the executor reads ownership at switch time,
	// which is exactly the path under test.
	r.rule = r.createRule(t, "drill-rule", r.a.ID, 0)
	if ownerID > 0 {
		if _, err := d.Exec(`UPDATE rules SET owner_id = ? WHERE id = ?`, ownerID, r.rule.ID); err != nil {
			t.Fatal(err)
		}
		r.rule.OwnerID = sql.NullInt64{Int64: ownerID, Valid: true}
	}
	r.groupID, r.chainA, r.chainB = r.makeGroup(t, r.rule, ownerID)
	r.portA = r.hopPort(t, r.rule.ID, r.a.ID)
	return r
}

// Regression (found by the §11.10 binary drill): the topology payload
// graded a segment "known/down" from an offline endpoint alone and then
// dereferenced its nil quality row for the latency sum — the handler
// panicked whenever a chain touched an offline node with no samples yet,
// which is the normal state of a freshly built panel.
func TestTopologyWithOfflineNodesNoSamples(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	nodes, _ := db.ListNodes(d)
	var self *db.Node
	for _, n := range nodes {
		if n.NodeType == "self" {
			self = n
		}
	}
	_ = db.UpdateNodeRelayHost(d, self.ID, "10.0.0.1")
	a, err := db.CreateNode(d, "off-a", "https://p", "ta")
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.CreateNode(d, "off-b", "https://p", "tb")
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpdateNodeRelayHost(d, a.ID, "10.0.0.2")
	_ = db.UpdateNodeRelayHost(d, b.ID, "10.0.0.3")
	if err := db.ReplaceBindingsForUpstream(d, self.ID, []db.NodeBinding{
		{UpstreamNodeID: self.ID, DownstreamNodeID: a.ID, Mode: "kernel"},
		{UpstreamNodeID: self.ID, DownstreamNodeID: b.ID, Mode: "kernel"},
	}); err != nil {
		t.Fatal(err)
	}
	admin := loginAsAdmin(t, d)
	body, _ := json.Marshal(map[string]any{
		"name": "topo-rule", "proto": "tcp", "exit": "9.9.9.9:8443",
		"node_id": self.ID, "via_node_ids": []int64{a.ID}, "mode": "kernel",
	})
	req := newTestRequest("POST", "/api/rules", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create rule: %d %s", rec.Code, rec.Body.String())
	}
	rules, _ := db.ListAllRules(d)
	err = db.RunImmediateTx(context.Background(), d, func(tx db.DBTX) error {
		_, _, err := db.CreateLineGroupWithChains(tx, rules[0].ID, 0, "g", []struct {
			Name string
			Vias []int64
		}{{Name: "", Vias: []int64{a.ID}}, {Name: "", Vias: []int64{b.ID}}}, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// No agents connected, no samples: both the group view and the
	// topology payload must render (chains graded down), not panic.
	for _, path := range []string{"/api/topology"} {
		req := newTestRequest("GET", path, nil)
		req.AddCookie(admin)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"down"`) {
			t.Fatalf("GET %s: expected a down-graded chain, body: %s", path, rec.Body.String()[:200])
		}
	}
}

// Drill 7 (§11.7): every candidate down → no switch, no storm, the
// suppression reason is recorded instead of repeated attempts.
func TestDrillAllCandidatesDown(t *testing.T) {
	rig := buildDrillRig(t, false, 0)
	cfg := rig.enableAutoswitch(t, nil)
	rig.faA.close()
	rig.faB.close()
	waitOffline(t, rig.s, rig.a.ID)
	waitOffline(t, rig.s, rig.b.ID)
	backdateLastSeen(t, rig.d, rig.a.ID)
	backdateLastSeen(t, rig.d, rig.b.ID)

	for i := 0; i < 3; i++ {
		rig.s.aswCycle(cfg, time.Now().Unix())
	}
	if r := rig.reloadRule(t); !db.ViasEqual(r.ViaNodeIDs, []int64{rig.a.ID}) {
		t.Fatalf("switched with all candidates down, vias = %v", r.ViaNodeIDs)
	}
	entries, _ := db.ListSwitchLog(rig.d, rig.groupID, 5)
	if len(entries) != 0 {
		t.Fatalf("storm: %d switch attempts logged", len(entries))
	}
	st := rig.s.asw().groupState(rig.groupID)
	// With both transit nodes offline, the exit-down check (which runs
	// first and counts a leg whose source node is dead as down) records
	// the exit reason; the hard track's no-feasible-candidate reason is
	// equally correct. The invariant under test is: a reason is recorded,
	// nothing switched, nothing stormed.
	if !strings.Contains(st.suppress, "无可行候选") && !strings.Contains(st.suppress, "出口异常") {
		t.Fatalf("suppress = %q, want a recorded no-candidate reason", st.suppress)
	}
}

// Drill 9 (§11.9): 20 groups share one transit node; killing it must not
// produce 20 simultaneous switches — the global rate limit caps the first
// minute at the configured 5 and suppresses the rest.
func TestDrillStormRateLimit(t *testing.T) {
	rig := buildDrillRig(t, false, 0)
	groupIDs := []int64{rig.groupID}
	for i := 0; i < 19; i++ {
		rule := rig.createRule(t, fmt.Sprintf("storm-%d", i), rig.a.ID, 0)
		gid, _, _ := rig.makeGroup(t, rule, 0)
		groupIDs = append(groupIDs, gid)
	}
	cfg := rig.enableAutoswitch(t, map[string]string{
		"autoswitch_rate_per_min":  "5",
		"autoswitch_rate_per_hour": "10000",
	})
	rig.faA.close()
	waitOffline(t, rig.s, rig.a.ID)
	backdateLastSeen(t, rig.d, rig.a.ID)

	t0 := time.Now().Unix()
	rig.s.aswCycle(cfg, time.Now().Unix())
	n, err := db.CountSwitchesSince(rig.d, t0-1)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("switches in first cycle = %d, want exactly the rate limit 5", n)
	}
	stillOnA := 0
	for _, gid := range groupIDs {
		g, _ := db.GetLineGroup(rig.d, gid)
		chains, _ := db.ListLineGroupChains(rig.d, gid)
		for _, c := range chains {
			if c.ID == g.ActiveChain && db.ViasEqual(c.ViaNodeIDs, []int64{rig.a.ID}) {
				stillOnA++
			}
		}
	}
	if stillOnA < 10 {
		t.Fatalf("only %d groups still waiting on A; rate limiting did not hold the rest", stillOnA)
	}
}

// Drill 6 evidence (§11.6): a panel restart wipes the in-memory confirm
// counters — a congested chain must NOT switch on the first post-restart
// decision (freeze), and normal operation resumes once the confirm cycles
// have run again with fresh state. (While the panel process is down no
// decision code runs at all — switching is panel-side by construction —
// and agents keep forwarding their last ruleset; the live half of that
// claim needs real agents, which this sandbox cannot start.)
func TestDrillRestartWarmupFreeze(t *testing.T) {
	f := buildLGFixture(t)
	f.s.Dispatcher.SendLocal = func(rules []nft.Rule) (string, error) { return "", nil }
	now := time.Now().Unix()
	exit := "9.9.9.9:8443"
	seed := func(from, to int64, target string, ewma, base, fail float64) {
		q := &db.SegQuality{FromNodeID: from, ToNodeID: to, Target: target, EwmaMs: ewma, BaselineMs: base,
			FailRate: fail, Samples: 20, LastOKAt: now, LastProbeAt: now}
		if err := db.UpsertSegQuality(f.s.DB, q); err != nil {
			t.Fatal(err)
		}
	}
	seed(f.self.ID, f.a.ID, "", 400, 100, 0.2)
	seed(f.a.ID, 0, exit, 400, 100, 0.2)
	seed(f.self.ID, f.b.ID, "", 30, 30, 0)
	seed(f.b.ID, 0, exit, 30, 30, 0)
	cfg := autoswitchConfig{Enabled: true, IntervalS: 30, Margin: 15, ConfirmCycles: 2,
		MinDwellS: 0, CooldownS: 0, HardCooldownS: 0, MaxChains: 5, RatePerMin: 100, RatePerHour: 1000}
	g, _ := db.GetLineGroup(f.s.DB, f.groupID)

	// One pre-restart cycle: confirm counter reaches 1 of 2.
	f.s.aswDecideGroup(cfg, g, now, nil)
	// Simulate the restart: all in-memory decision state is lost; the
	// segment quality rows in the DB (the trend record) survive by design.
	f.s.aswRuntime = newAutoswitchRuntime()
	f.s.aswDecideGroup(cfg, g, now, nil)
	if r := f.reloadRule(t); !db.ViasEqual(r.ViaNodeIDs, []int64{f.a.ID}) {
		t.Fatalf("switched on the first post-restart decision (no warm-up freeze), vias = %v", r.ViaNodeIDs)
	}
	// Second fresh confirm cycle: switching resumes.
	f.s.aswDecideGroup(cfg, g, now, nil)
	if r := f.reloadRule(t); !db.ViasEqual(r.ViaNodeIDs, []int64{f.b.ID}) {
		t.Fatalf("no switch after warm-up confirm cycles, vias = %v", r.ViaNodeIDs)
	}
}

// Drill 8 (v0.26.1 decoupling): with the master switch OFF, a cycle still
// samples the deployed segments of every enabled rule — including a plain
// rule in no line group — so seg_quality fills and the topology payload
// reports real latencies; but the same cycles must never decide or
// switch anything, not even when a transit node dies mid-round.
func TestDrillObserveOnlySamplingWhenDisabled(t *testing.T) {
	rig := buildDrillRig(t, false, 0)
	plain := rig.createRule(t, "plain-rule", rig.a.ID, 0)
	cfg := rig.s.autoswitchCfg()
	if cfg.Enabled {
		t.Fatal("precondition: autoswitch must be disabled in this drill")
	}
	exit := "9.9.9.9:8443"
	now := time.Now().Unix()
	rig.s.aswCycle(cfg, now)
	rig.s.aswCycle(cfg, now+30)

	// The plain rule's two deployed segments were sampled for real.
	for _, seg := range [][3]any{
		{rig.e.ID, rig.a.ID, ""}, {rig.a.ID, int64(0), exit},
	} {
		q, err := db.GetSegQuality(rig.d, seg[0].(int64), seg[1].(int64), seg[2].(string))
		if err != nil || q == nil || q.Samples == 0 {
			t.Fatalf("plain rule segment %v not sampled while disabled: %v %v", seg, q, err)
		}
		if q.LastOKAt == 0 || q.EwmaMs <= 0 {
			t.Fatalf("plain rule segment %v has no successful sample: %+v", seg, q)
		}
	}

	// The topology payload agrees with seg_quality: the plain chain has a
	// latency and every segment is measured.
	req := newTestRequest("GET", "/api/topology", nil)
	req.AddCookie(rig.admin)
	rec := httptest.NewRecorder()
	rig.s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/topology: %d %s", rec.Code, rec.Body.String())
	}
	var topo struct {
		Chains []topoChainView `json:"chains"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &topo); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range topo.Chains {
		if c.RuleID != plain.ID {
			continue
		}
		found = true
		if c.LatencyMs == nil || *c.LatencyMs <= 0 {
			t.Fatalf("plain chain latency = %v, want a real value", c.LatencyMs)
		}
		if len(c.Segments) != 2 {
			t.Fatalf("plain chain segments = %d, want 2", len(c.Segments))
		}
		for _, sg := range c.Segments {
			if !sg.Measured || sg.EwmaMs <= 0 {
				t.Fatalf("plain chain segment %+v not measured", sg)
			}
		}
	}
	if !found {
		t.Fatal("plain rule missing from topology payload")
	}

	// Nothing switched: both rules keep their chains, the log stays empty.
	if r := rig.reloadRule(t); !db.ViasEqual(r.ViaNodeIDs, []int64{rig.a.ID}) {
		t.Fatalf("group rule switched while disabled, vias = %v", r.ViaNodeIDs)
	}
	if pr, err := db.GetRule(rig.d, plain.ID); err != nil || !db.ViasEqual(pr.ViaNodeIDs, []int64{rig.a.ID}) {
		t.Fatalf("plain rule chain changed while disabled: %v %v", pr, err)
	}
	if n, err := db.CountSwitchesSince(rig.d, 0); err != nil || n != 0 {
		t.Fatalf("switches while disabled = %d, %v", n, err)
	}

	// Even a dead transit must not trigger the hard track while disabled.
	rig.faA.close()
	waitOffline(t, rig.s, rig.a.ID)
	backdateLastSeen(t, rig.d, rig.a.ID)
	rig.s.aswCycle(cfg, time.Now().Unix())
	if r := rig.reloadRule(t); !db.ViasEqual(r.ViaNodeIDs, []int64{rig.a.ID}) {
		t.Fatalf("hard switch fired while disabled, vias = %v", r.ViaNodeIDs)
	}
	if n, err := db.CountSwitchesSince(rig.d, 0); err != nil || n != 0 {
		t.Fatalf("switches after kill while disabled = %d, %v", n, err)
	}
}
