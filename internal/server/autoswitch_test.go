package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"nft/internal/db"
	"nft/internal/nft"
	"nft/internal/wsproto"
)

// --- pure scoring ---

func TestSegScoreOf(t *testing.T) {
	now := time.Now().Unix()
	cases := []struct {
		name      string
		q         *db.SegQuality
		fromDown  bool
		wantKnown bool
		wantHard  bool
		wantScore int // -1 = don't care exact value
		wantGrade string
	}{
		{"never sampled", nil, false, false, false, -1, ""},
		{"zero samples", &db.SegQuality{}, false, false, false, -1, ""},
		{"endpoint down", &db.SegQuality{Samples: 5, EwmaMs: 20, BaselineMs: 20}, true, true, true, 0, "down"},
		{"perfect", &db.SegQuality{Samples: 10, EwmaMs: 20, BaselineMs: 20, LastOKAt: now, LastProbeAt: now}, false, true, false, 100, "smooth"},
		{"last probe failed majority", &db.SegQuality{Samples: 10, EwmaMs: 20, BaselineMs: 20, FailRate: 0.6, LastOKAt: now - 100, LastProbeAt: now}, false, true, true, 0, "down"},
		{"slow and drifted", &db.SegQuality{Samples: 10, EwmaMs: 400, BaselineMs: 100, FailRate: 0.2, LastOKAt: now, LastProbeAt: now}, false, true, false, 23, "congested"},
		{"mild latency", &db.SegQuality{Samples: 10, EwmaMs: 150, BaselineMs: 140, LastOKAt: now, LastProbeAt: now}, false, true, false, 85, "smooth"},
	}
	for _, tc := range cases {
		score, known, hard := segScoreOf(tc.q, tc.fromDown, false)
		if known != tc.wantKnown || hard != tc.wantHard {
			t.Errorf("%s: known=%v hard=%v, want %v/%v", tc.name, known, hard, tc.wantKnown, tc.wantHard)
			continue
		}
		if tc.wantScore >= 0 && score != tc.wantScore {
			t.Errorf("%s: score=%d, want %d", tc.name, score, tc.wantScore)
		}
		if tc.wantGrade != "" && known {
			g := gradeOf(score)
			if hard {
				g = "down"
			}
			if g != tc.wantGrade {
				t.Errorf("%s: grade=%s, want %s", tc.name, g, tc.wantGrade)
			}
		}
	}
}

func TestBestTargetsRespectCoarse(t *testing.T) {
	mk := func(score *int, coarse, feasible bool) *chainEval {
		return &chainEval{Score: score, Coarse: coarse, Feasible: feasible, Grade: "smooth"}
	}
	s50, s90 := 50, 90
	evals := map[int64]*chainEval{
		1: mk(&s50, false, true), // active
		2: mk(&s90, true, true),  // coarse high score
		3: mk(nil, true, true),   // unknown
		4: mk(&s50, false, false),
	}
	if got := bestQualityTarget(evals, 1); got != nil {
		t.Fatalf("quality target = %+v, want nil (only coarse/unknown candidates)", got)
	}
	if got := bestHardTarget(evals, 1); got == nil || got.Score == nil || *got.Score != 90 {
		t.Fatalf("hard target = %+v, want the coarse 90", got)
	}
	evals[5] = mk(&s90, false, true)
	if got := bestQualityTarget(evals, 1); got == nil || *got.Score != 90 {
		t.Fatalf("quality target after adding measured 90 = %+v", got)
	}
}

// --- integration fixture ---

type lgFixture struct {
	s       *Server
	self    *db.Node
	a, b    *db.Node
	rule    *db.Rule
	groupID int64
	chainA  int64
	chainB  int64
}

// connectFakeAgent attaches a protocol-faithful fake agent to the server's
// hub: it hellos with the node's token and acks apply_ruleset / probe
// frames. fail, when set true, makes it refuse rulesets (OK=false).
func connectFakeAgent(t *testing.T, s *Server, token string, fail *atomic.Bool) {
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
			_, b, err := c.Read(context.Background())
			if err != nil {
				return
			}
			var e wsproto.Envelope
			if json.Unmarshal(b, &e) != nil {
				continue
			}
			write := func(typ string, payload any) {
				p, _ := json.Marshal(payload)
				out, _ := json.Marshal(wsproto.Envelope{Type: typ, ID: e.ID, Payload: p})
				_ = c.Write(context.Background(), websocket.MessageText, out)
			}
			switch e.Type {
			case wsproto.TypeApplyRuleset:
				var ar wsproto.ApplyRuleset
				_ = json.Unmarshal(e.Payload, &ar)
				ack := wsproto.ApplyAck{Rev: ar.Rev, OK: true}
				if fail != nil && fail.Load() {
					ack.OK = false
					ack.Error = "fake agent refused the ruleset"
				}
				write(wsproto.TypeApplyAck, ack)
			case wsproto.TypeProbe:
				write(wsproto.TypeProbeAck, wsproto.ProbeAck{OK: true, Latency: 7})
			case wsproto.TypePing:
				out, _ := json.Marshal(wsproto.Envelope{Type: wsproto.TypePong, ID: e.ID, Payload: e.Payload})
				_ = c.Write(context.Background(), websocket.MessageText, out)
			}
		}
	}()
}

func buildLGFixture(t *testing.T) *lgFixture {
	t.Helper()
	d := openDB(t)
	s := newServer(t, d)
	nodes, err := db.ListNodes(d)
	if err != nil {
		t.Fatal(err)
	}
	var self *db.Node
	for _, n := range nodes {
		if n.NodeType == "self" {
			self = n
		}
	}
	if self == nil {
		t.Fatal("no self node")
	}
	_ = db.UpdateNodeRelayHost(d, self.ID, "3.3.3.3")
	a, err := db.CreateNode(d, "via-a", "https://p", "ta")
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.CreateNode(d, "via-b", "https://p", "tb")
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpdateNodeRelayHost(d, a.ID, "1.1.1.1")
	_ = db.UpdateNodeRelayHost(d, b.ID, "2.2.2.2")
	if err := db.ReplaceBindingsForUpstream(d, self.ID, []db.NodeBinding{
		{UpstreamNodeID: self.ID, DownstreamNodeID: a.ID, Mode: "kernel"},
		{UpstreamNodeID: self.ID, DownstreamNodeID: b.ID, Mode: "kernel"},
	}); err != nil {
		t.Fatal(err)
	}
	connectFakeAgent(t, s, "ta", nil)
	connectFakeAgent(t, s, "tb", nil)
	admin := loginAsAdmin(t, d)
	// Create exactly like the real frontend does: node_id + via_node_ids.
	body, _ := json.Marshal(map[string]any{
		"name": "lg-rule", "proto": "tcp", "exit": "9.9.9.9:8443",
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
	if len(rules) != 1 {
		t.Fatalf("rules = %d", len(rules))
	}
	rule := rules[0]
	f := &lgFixture{s: s, self: self, a: a, b: b, rule: rule}
	err = db.RunImmediateTx(context.Background(), d, func(tx db.DBTX) error {
		var err error
		f.groupID, _, err = db.CreateLineGroupWithChains(tx, rule.ID, 0, "g", []struct {
			Name string
			Vias []int64
		}{{Name: "", Vias: []int64{a.ID}}, {Name: "", Vias: []int64{b.ID}}}, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	chains, err := db.ListLineGroupChains(d, f.groupID)
	if err != nil || len(chains) != 2 {
		t.Fatalf("chains = %v, %v", chains, err)
	}
	f.chainA, f.chainB = chains[0].ID, chains[1].ID
	return f
}

func (f *lgFixture) reloadRule(t *testing.T) *db.Rule {
	t.Helper()
	r, err := db.GetRule(f.s.DB, f.rule.ID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestManualSwitchAppliedAndLogged(t *testing.T) {
	f := buildLGFixture(t)
	var calls int32
	f.s.Dispatcher.SendLocal = func(rules []nft.Rule) (string, error) {
		atomic.AddInt32(&calls, 1)
		return "", nil
	}
	res, err := f.s.executeLineGroupSwitch(f.groupID, f.chainB, "manual", "admin:1")
	if err != nil {
		t.Fatalf("switch: %v", err)
	}
	if res != "applied" {
		t.Fatalf("result = %q, want applied", res)
	}
	r := f.reloadRule(t)
	if !db.ViasEqual(r.ViaNodeIDs, []int64{f.b.ID}) {
		t.Fatalf("rule vias = %v, want [%d]", r.ViaNodeIDs, f.b.ID)
	}
	g, _ := db.GetLineGroup(f.s.DB, f.groupID)
	if g.ActiveChain != f.chainB {
		t.Fatalf("active chain = %d, want %d", g.ActiveChain, f.chainB)
	}
	entries, _ := db.ListSwitchLog(f.s.DB, f.groupID, 5)
	if len(entries) != 1 || entries[0].Reason != "manual" || entries[0].Result != "applied" {
		t.Fatalf("log = %+v", entries)
	}
	if atomic.LoadInt32(&calls) == 0 {
		t.Fatal("dispatch never invoked")
	}
	// Switching to the already-active chain is a clean refusal.
	if _, err := f.s.executeLineGroupSwitch(f.groupID, f.chainB, "manual", "admin:1"); !errors.Is(err, errSwitchNoop) {
		t.Fatalf("noop switch err = %v, want errSwitchNoop", err)
	}
}

func TestManualSwitchEntryFailureRollsBack(t *testing.T) {
	f := buildLGFixture(t)
	var calls int32
	f.s.Dispatcher.SendLocal = func(rules []nft.Rule) (string, error) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			return "", errors.New("entry refused the ruleset")
		}
		return "", nil
	}
	res, err := f.s.executeLineGroupSwitch(f.groupID, f.chainB, "manual", "admin:1")
	if err != nil {
		t.Fatalf("switch: %v", err)
	}
	if res != "failed_rolled_back" {
		t.Fatalf("result = %q, want failed_rolled_back", res)
	}
	r := f.reloadRule(t)
	if !db.ViasEqual(r.ViaNodeIDs, []int64{f.a.ID}) {
		t.Fatalf("rule vias after rollback = %v, want [%d]", r.ViaNodeIDs, f.a.ID)
	}
	g, _ := db.GetLineGroup(f.s.DB, f.groupID)
	if g.ActiveChain != f.chainA {
		t.Fatalf("active chain after rollback = %d, want %d", g.ActiveChain, f.chainA)
	}
	entries, _ := db.ListSwitchLog(f.s.DB, f.groupID, 5)
	if len(entries) != 2 {
		t.Fatalf("log entries = %d, want 2 (manual + rollback)", len(entries))
	}
	byReason := map[string]string{}
	for _, e := range entries {
		byReason[e.Reason] = e.Result
	}
	if byReason["manual"] != "failed_rolled_back" || byReason["rollback"] != "applied" {
		t.Fatalf("log results = %v", byReason)
	}
}

func TestSwitchPrecheckRefusesMissingGrant(t *testing.T) {
	f := buildLGFixture(t)
	f.s.Dispatcher.SendLocal = func(rules []nft.Rule) (string, error) { return "", nil }
	uid, err := db.CreateUser(f.s.DB, "lg-user", "x", "user")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.GrantNode(f.s.DB, uid, f.a.ID, 10, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.GrantNode(f.s.DB, uid, f.self.ID, 10, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`UPDATE rules SET owner_id=? WHERE id=?`, uid, f.rule.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.executeLineGroupSwitch(f.groupID, f.chainB, "manual", "admin:1")
	if err == nil || !strings.Contains(err.Error(), "无授权") {
		t.Fatalf("switch err = %v, want grant-missing precheck refusal", err)
	}
	r := f.reloadRule(t)
	if !db.ViasEqual(r.ViaNodeIDs, []int64{f.a.ID}) {
		t.Fatalf("rule vias changed despite refusal: %v", r.ViaNodeIDs)
	}
	if n, _ := db.CountSwitchesSince(f.s.DB, 0); n != 0 {
		t.Fatalf("switch log rows = %d, want 0 after refused switch", n)
	}
}

func TestEngineQualitySwitchAfterConfirmCycles(t *testing.T) {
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
	// Active chain (via A) congested on both segments; candidate (via B) clean.
	seed(f.self.ID, f.a.ID, "", 400, 100, 0.2)
	seed(f.a.ID, 0, exit, 400, 100, 0.2)
	seed(f.self.ID, f.b.ID, "", 30, 30, 0)
	seed(f.b.ID, 0, exit, 30, 30, 0)

	cfg := autoswitchConfig{Enabled: true, IntervalS: 30, Margin: 15, ConfirmCycles: 2,
		MinDwellS: 0, CooldownS: 0, HardCooldownS: 0, MaxChains: 5, RatePerMin: 100, RatePerHour: 1000}
	g, _ := db.GetLineGroup(f.s.DB, f.groupID)
	f.s.aswDecideGroup(cfg, g, now, nil)
	if r := f.reloadRule(t); !db.ViasEqual(r.ViaNodeIDs, []int64{f.a.ID}) {
		t.Fatalf("switched after 1 confirm cycle, vias = %v", r.ViaNodeIDs)
	}
	f.s.aswDecideGroup(cfg, g, now, nil)
	r := f.reloadRule(t)
	if !db.ViasEqual(r.ViaNodeIDs, []int64{f.b.ID}) {
		t.Fatalf("no quality switch after confirm cycles, vias = %v", r.ViaNodeIDs)
	}
	entries, _ := db.ListSwitchLog(f.s.DB, f.groupID, 5)
	if len(entries) != 1 || entries[0].Reason != "quality" || entries[0].Result != "applied" {
		t.Fatalf("log = %+v", entries)
	}
}

func TestDriftDetectionAndAdopt(t *testing.T) {
	f := buildLGFixture(t)
	f.s.Dispatcher.SendLocal = func(rules []nft.Rule) (string, error) { return "", nil }
	cfg := autoswitchConfig{Enabled: true, IntervalS: 30, Margin: 15, ConfirmCycles: 2,
		MinDwellS: 0, CooldownS: 0, HardCooldownS: 0, MaxChains: 5, RatePerMin: 100, RatePerHour: 1000}
	// Simulate a manual chain edit in the rule editor.
	if _, err := f.s.DB.Exec(`UPDATE rules SET via_node_ids='[`+strconv.FormatInt(f.b.ID, 10)+`]' WHERE id=?`, f.rule.ID); err != nil {
		t.Fatal(err)
	}
	g, _ := db.GetLineGroup(f.s.DB, f.groupID)
	f.s.aswDecideGroup(cfg, g, time.Now().Unix(), nil)
	g, _ = db.GetLineGroup(f.s.DB, f.groupID)
	if !g.Drift {
		t.Fatal("drift not detected after manual chain edit")
	}
	res, err := f.s.switchChain(f.groupID, f.chainB, switchOpts{
		reason: "manual", actor: "admin:1", bypassRate: true, resolveDriftTo: f.chainB,
	})
	if err != nil || res != "applied" {
		t.Fatalf("adopt: res=%q err=%v", res, err)
	}
	g, _ = db.GetLineGroup(f.s.DB, f.groupID)
	if g.Drift || g.ActiveChain != f.chainB {
		t.Fatalf("after adopt: drift=%v active=%d, want false/%d", g.Drift, g.ActiveChain, f.chainB)
	}
}

func TestAutoswitchSettingsRoundtrip(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	cfg := s.autoswitchCfg()
	if cfg.Enabled || cfg.IntervalS != 30 || cfg.Margin != 15 || cfg.MaxChains != 5 {
		t.Fatalf("defaults = %+v", cfg)
	}
	on := true
	interval := 45
	if err := s.saveAutoswitchSettings(&autoswitchSettingsIn{Enabled: &on, IntervalS: &interval}); err != nil {
		t.Fatal(err)
	}
	cfg = s.autoswitchCfg()
	if !cfg.Enabled || cfg.IntervalS != 45 {
		t.Fatalf("after save = %+v", cfg)
	}
	bad := 5
	if err := s.saveAutoswitchSettings(&autoswitchSettingsIn{IntervalS: &bad}); err == nil {
		t.Fatal("out-of-range interval accepted")
	}
	view := s.autoswitchSettingsView()
	if view["enabled"] != true || view["probe_interval_s"] != 45 {
		t.Fatalf("view = %v", view)
	}
}
