package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nft/internal/db"
)

// ---------------------------------------------------------------------------
// Multi-line auto-switching (线路组). Panel-side only: sampling reuses the
// existing probe frame, switching reuses the rule-edit regeneration path.
// Sampling and decisions are decoupled (v0.26.1): the sampler always runs
// and covers the deployed segments + exit legs of every enabled rule
// (grouped or not), so the topology page's segment latencies stay live.
// Only decisions are gated by the autoswitch_enabled setting (default
// off): when off the engine samples, scores and displays, but never
// executes a switch.
// ---------------------------------------------------------------------------

type autoswitchConfig struct {
	Enabled       bool
	IntervalS     int
	Margin        int
	ConfirmCycles int
	MinDwellS     int
	CooldownS     int
	HardCooldownS int
	MaxChains     int
	RatePerMin    int
	RatePerHour   int
	// Segment degradation alerts (v0.26.2): independent of the master
	// switch above — the sampler always runs, so a segment that stays
	// congested/down for SegAlertCycles consecutive cycles raises one
	// alert through the node-alert channels, at most once per
	// SegAlertCooldownS per segment.
	SegAlertEnabled   bool
	SegAlertCycles    int
	SegAlertCooldownS int
}

func (s *Server) autoswitchCfg() autoswitchConfig {
	get := func(key, def string) string {
		v, err := db.GetSetting(s.DB, key)
		if err != nil || strings.TrimSpace(v) == "" {
			return def
		}
		return strings.TrimSpace(v)
	}
	atoi := func(key string, def, lo, hi int) int {
		n, err := strconv.Atoi(get(key, strconv.Itoa(def)))
		if err != nil {
			return def
		}
		if n < lo {
			return lo
		}
		if n > hi {
			return hi
		}
		return n
	}
	return autoswitchConfig{
		Enabled:           get("autoswitch_enabled", "") == "1",
		IntervalS:         atoi("autoswitch_probe_interval_s", 30, 15, 120),
		Margin:            atoi("autoswitch_margin", 15, 1, 100),
		ConfirmCycles:     atoi("autoswitch_confirm_cycles", 3, 1, 20),
		MinDwellS:         atoi("autoswitch_min_dwell_s", 600, 0, 86400),
		CooldownS:         atoi("autoswitch_cooldown_s", 600, 0, 86400),
		HardCooldownS:     atoi("autoswitch_hard_cooldown_s", 120, 0, 3600),
		MaxChains:         atoi("autoswitch_max_chains", 5, 2, 20),
		RatePerMin:        atoi("autoswitch_rate_per_min", 5, 1, 600),
		RatePerHour:       atoi("autoswitch_rate_per_hour", 30, 1, 10000),
		SegAlertEnabled:   get("seg_alert_enabled", "1") != "0",
		SegAlertCycles:    atoi("seg_alert_cycles", 3, 1, 20),
		SegAlertCooldownS: atoi("seg_alert_cooldown_s", 3600, 60, 86400),
	}
}

// --- segment identity -------------------------------------------------------

// segRef identifies one sampled segment: an ordered physical node pair, or
// the exit leg when To == 0 (Target holds the exit host:port).
type segRef struct {
	From   int64
	To     int64
	Target string
}

func (k segRef) exitLeg() bool { return k.To == 0 }

// chainSegments derives the physical segment list of a chain from its
// expanded hops: hop i sits on hops[i].NodeID and dials the next hop (or the
// exit for the last hop).
func chainSegments(r *db.Rule, hops []db.HopInput) []segRef {
	segs := make([]segRef, 0, len(hops))
	for i, h := range hops {
		if i+1 < len(hops) {
			segs = append(segs, segRef{From: h.NodeID, To: hops[i+1].NodeID})
		} else {
			segs = append(segs, segRef{From: h.NodeID, To: 0, Target: net.JoinHostPort(r.ExitHost, strconv.Itoa(r.ExitPort))})
		}
	}
	return segs
}

// --- scoring (pure) ---------------------------------------------------------

// segScoreOf grades one segment from its quality cache row. known=false
// means the segment has never been sampled (an "unknown" segment). hard
// reports the design's hard-failure condition: the last probe failed with a
// window fail rate >= 0.5, or either endpoint is offline/disabled.
func segScoreOf(q *db.SegQuality, fromDown, toDown bool) (score int, known bool, hard bool) {
	if fromDown || toDown {
		return 0, true, true
	}
	if q == nil || q.Samples == 0 {
		return 0, false, false
	}
	if q.LastProbeAt > q.LastOKAt && q.FailRate >= 0.5 {
		return 0, true, true
	}
	pen := 0.0
	if q.EwmaMs > 50 {
		pen += math.Min((q.EwmaMs-50)*0.15, 30)
	}
	drift := 1.0
	if q.BaselineMs > 0 {
		drift = q.EwmaMs / q.BaselineMs
	}
	if drift > 1.5 {
		pen += math.Min((drift-1.5)*20, 35)
	}
	pen += q.FailRate * 60
	pen += math.Min(q.JitterMs*0.1, 10)
	sc := int(math.Round(100 - pen))
	if sc < 0 {
		sc = 0
	}
	if sc > 100 {
		sc = 100
	}
	return sc, true, false
}

func gradeOf(score int) string {
	switch {
	case score >= 80:
		return "smooth"
	case score >= 50:
		return "normal"
	default:
		return "congested"
	}
}

// --- in-memory engine state -------------------------------------------------

type segObs struct {
	ok  bool
	lat int
}

type segWindow struct {
	obs []segObs // chronological, capped at 20
}

func (w *segWindow) push(o segObs) {
	w.obs = append(w.obs, o)
	if len(w.obs) > 20 {
		w.obs = append([]segObs{}, w.obs[len(w.obs)-20:]...)
	}
}

func (w *segWindow) failRate() float64 {
	if len(w.obs) == 0 {
		return 0
	}
	f := 0
	for _, o := range w.obs {
		if !o.ok {
			f++
		}
	}
	return float64(f) / float64(len(w.obs))
}

// jitter is the mean absolute deviation of successful samples' latencies —
// a statistical derivative of the probe's single latency field, not a
// link-layer measurement.
func (w *segWindow) jitter() float64 {
	var lats []float64
	for _, o := range w.obs {
		if o.ok {
			lats = append(lats, float64(o.lat))
		}
	}
	if len(lats) < 2 {
		return 0
	}
	mean := 0.0
	for _, v := range lats {
		mean += v
	}
	mean /= float64(len(lats))
	dev := 0.0
	for _, v := range lats {
		dev += math.Abs(v - mean)
	}
	return dev / float64(len(lats))
}

type aswGroupState struct {
	hardCycles    int
	congestCycles int
	lastSwitchAt  int64
	lastReason    string
	seeded        bool
	exitDown      bool
	suppress      string
	suppressAt    int64
}

type histAcc struct {
	sumMs   float64
	fails   int
	samples int
}

// autoswitchRuntime holds everything that must not survive a restart as
// fact: sample windows (fail rate restarts with the process), suppression
// reasons, alert latches and the sampling rotation cursor.
// segAlertState tracks one deployed segment's degradation-alert progress:
// consecutive bad (congested/down) cycles, when the bad streak started, and
// when the last alert went out (cooldown + recovery bookkeeping).
type segAlertState struct {
	badCycles int
	since     int64
	alerted   bool
	alertedAt int64
}

type autoswitchRuntime struct {
	mu           sync.Mutex
	segMu        sync.Mutex // serializes seg_quality read-modify-write (N-A1)
	windows      map[segRef]*segWindow
	groups       map[int64]*aswGroupState
	locks        map[int64]*sync.Mutex
	alerted      map[string]bool
	retestAt     map[int64]int64
	hist         map[segRef]*histAcc
	histBuck     int64
	lastCycle    int64
	cursor       int
	startedAt    int64
	segAlerts    map[segRef]*segAlertState
	groupAlertAt map[int64]int64
	// segLoaded marks that persisted segment alert states (v0.26.8) have
	// been read back into segAlerts; persist/delete mirror state changes
	// to the alert_state table. Nil callbacks (unit tests) keep the old
	// pure in-memory behaviour.
	segLoaded   bool
	persistFn   func(key, value string)
	unpersistFn func(key string)
}

func newAutoswitchRuntime() *autoswitchRuntime {
	return &autoswitchRuntime{
		windows:      map[segRef]*segWindow{},
		groups:       map[int64]*aswGroupState{},
		locks:        map[int64]*sync.Mutex{},
		alerted:      map[string]bool{},
		retestAt:     map[int64]int64{},
		hist:         map[segRef]*histAcc{},
		segAlerts:    map[segRef]*segAlertState{},
		groupAlertAt: map[int64]int64{},
	}
}

func (s *Server) asw() *autoswitchRuntime {
	s.aswMu.Lock()
	defer s.aswMu.Unlock()
	if s.aswRuntime == nil {
		s.aswRuntime = newAutoswitchRuntime()
		if s.DB != nil {
			rt := s.aswRuntime
			rt.persistFn = func(key, value string) { _ = db.SetAlertState(s.DB, key, value) }
			rt.unpersistFn = func(key string) { _ = db.DeleteAlertState(s.DB, key) }
			s.loadPersistedRuntimeStates(rt)
		}
	}
	return s.aswRuntime
}

func (rt *autoswitchRuntime) groupLock(id int64) *sync.Mutex {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	l, ok := rt.locks[id]
	if !ok {
		l = &sync.Mutex{}
		rt.locks[id] = l
	}
	return l
}

func (rt *autoswitchRuntime) groupState(id int64) *aswGroupState {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	st, ok := rt.groups[id]
	if !ok {
		st = &aswGroupState{}
		rt.groups[id] = st
	}
	return st
}

func (rt *autoswitchRuntime) setSuppress(id int64, reason string, at int64) {
	st := rt.groupState(id)
	rt.mu.Lock()
	st.suppress = reason
	st.suppressAt = at
	snap := *st
	rt.mu.Unlock()
	// Mirror the group bookkeeping (suppression, bad-cycle counters,
	// last switch) so a restart resumes mid-cooldown instead of
	// forgetting the fuse state (v0.26.8). setSuppress runs on every
	// engine decision for the group, so the snapshot stays current.
	if rt.persistFn != nil {
		b, _ := json.Marshal(groupStatePersist{
			HardCycles: snap.hardCycles, CongestCycles: snap.congestCycles,
			LastSwitchAt: snap.lastSwitchAt, LastReason: snap.lastReason,
			Suppress: snap.suppress, SuppressAt: snap.suppressAt, ExitDown: snap.exitDown,
		})
		rt.persistFn(groupStateKey(id), string(b))
	}
}

// pruneStale drops runtime entries whose group or segment is no longer
// live (L-A2). Alert latch keys are "<kind>:<groupID>"; unparseable keys
// are kept. Deleting a dead group's lock entry is safe: the group is
// gone, so no legitimate holder can exist for it.
func (rt *autoswitchRuntime) pruneStale(liveGroups map[int64]bool, liveSegs map[segRef]bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for key := range rt.windows {
		if !liveSegs[key] {
			delete(rt.windows, key)
		}
	}
	for key := range rt.hist {
		if !liveSegs[key] {
			delete(rt.hist, key)
		}
	}
	for key := range rt.segAlerts {
		if !liveSegs[key] {
			delete(rt.segAlerts, key)
		}
	}
	for id := range rt.groups {
		if !liveGroups[id] {
			delete(rt.groups, id)
		}
	}
	for id := range rt.locks {
		if !liveGroups[id] {
			delete(rt.locks, id)
		}
	}
	for id := range rt.retestAt {
		if !liveGroups[id] {
			delete(rt.retestAt, id)
		}
	}
	for id := range rt.groupAlertAt {
		if !liveGroups[id] {
			delete(rt.groupAlertAt, id)
		}
	}
	for key := range rt.alerted {
		if idx := strings.LastIndex(key, ":"); idx >= 0 {
			if id, err := strconv.ParseInt(key[idx+1:], 10, 64); err == nil && !liveGroups[id] {
				delete(rt.alerted, key)
			}
		}
	}
}

func (rt *autoswitchRuntime) suppressOf(id int64) string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if st, ok := rt.groups[id]; ok {
		return st.suppress
	}
	return ""
}

// engineNodeDown reports the engine's offline verdict for a node: disabled,
// or not connected and last_seen older than the alert loop's 60s grace (the
// raw hub state alone flaps on reconnect blips). The panel's own self node
// is always "up" from the panel's point of view.
func (s *Server) engineNodeDown(n *db.Node, now int64) bool {
	if n == nil {
		return true
	}
	if n.Disabled {
		return true
	}
	if n.NodeType == "self" {
		return false
	}
	if s.Hub != nil && s.Hub.IsOnline(n.ID) {
		return false
	}
	if n.LastSeen != nil && *n.LastSeen > 0 && now-*n.LastSeen < 60 {
		return false
	}
	return true
}

// --- sampling ---------------------------------------------------------------

// probeSegment performs one probe for a segment and reports whether a
// sample was obtained at all (sampled=false means the segment has no
// deployed port to dial — it stays "unknown" this round).
func (s *Server) probeSegment(key segRef) (ok bool, latMs int, errStr string, sampled bool) {
	from, err := db.GetNode(s.DB, key.From)
	if err != nil || from == nil {
		return false, 0, "起始节点不存在", false
	}
	var target string
	if key.exitLeg() {
		target = key.Target
	} else {
		to, err := db.GetNode(s.DB, key.To)
		if err != nil || to == nil {
			return false, 0, "下一跳节点不存在", false
		}
		ports, err := db.ListenPortsOnNodeFromPrev(s.DB, key.From, key.To)
		if err != nil {
			return false, 0, err.Error(), false
		}
		if len(ports) == 0 {
			return false, 0, "", false
		}
		target, err = hopRelayTarget(to, ports[0])
		if err != nil {
			return false, 0, err.Error(), false
		}
	}
	if from.NodeType == "self" {
		start := time.Now()
		conn, err := dialPublicTarget(target)
		if err != nil {
			return false, 0, err.Error(), true
		}
		conn.Close()
		return true, int(time.Since(start).Milliseconds()), "", true
	}
	ack, err := s.Hub.SendProbe(key.From, target)
	if err != nil {
		return false, 0, err.Error(), true
	}
	if !ack.OK {
		msg := ack.Error
		if msg == "" {
			msg = "不通"
		}
		return false, 0, msg, true
	}
	return true, ack.Latency, "", true
}

// applySegSample folds one sample into the window, the seg_quality row and
// the pending 5-minute history bucket.
func (s *Server) applySegSample(key segRef, ok bool, latMs int, at int64) {
	rt := s.asw()
	rt.mu.Lock()
	w := rt.windows[key]
	if w == nil {
		w = &segWindow{}
		rt.windows[key] = w
	}
	w.push(segObs{ok: ok, lat: latMs})
	failRate := w.failRate()
	jitter := w.jitter()
	bucket := at / 300
	if rt.histBuck != bucket {
		rt.hist = map[segRef]*histAcc{}
		rt.histBuck = bucket
	}
	acc := rt.hist[key]
	if acc == nil {
		acc = &histAcc{}
		rt.hist[key] = acc
	}
	if ok {
		acc.sumMs += float64(latMs)
	}
	if !ok {
		acc.fails++
	}
	acc.samples++
	rt.mu.Unlock()

	// The Get -> EWMA -> Upsert sequence must be atomic per segment:
	// the engine sampler and a manual retest can fold samples into the
	// same segment concurrently, and an unlocked read-modify-write loses
	// one side's update (N-A1).
	rt.segMu.Lock()
	defer rt.segMu.Unlock()
	q, _ := db.GetSegQuality(s.DB, key.From, key.To, key.Target)
	if q == nil {
		q = &db.SegQuality{FromNodeID: key.From, ToNodeID: key.To, Target: key.Target}
	}
	q.LastProbeAt = at
	if ok {
		lat := float64(latMs)
		if q.Samples == 0 || q.EwmaMs == 0 {
			q.EwmaMs = lat
		} else {
			q.EwmaMs = 0.3*lat + 0.7*q.EwmaMs
		}
		if q.BaselineMs == 0 {
			q.BaselineMs = q.EwmaMs
		} else {
			q.BaselineMs = 0.02*lat + 0.98*q.BaselineMs
		}
		q.LastOKAt = at
	}
	q.FailRate = failRate
	q.JitterMs = jitter
	q.Samples++
	if err := db.UpsertSegQuality(s.DB, q); err != nil {
		log.Printf("autoswitch: upsert seg quality %v: %v", key, err)
	}
}

// flushSegHist writes the accumulated in-memory bucket samples into
// seg_quality_hist (weighted merge per bucket row).
func (s *Server) flushSegHist() {
	rt := s.asw()
	rt.mu.Lock()
	pending := rt.hist
	bucket := rt.histBuck
	rt.hist = map[segRef]*histAcc{}
	rt.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	for key, acc := range pending {
		if acc.samples == 0 {
			continue
		}
		avg := 0.0
		if acc.samples-acc.fails > 0 {
			avg = acc.sumMs / float64(acc.samples-acc.fails)
		}
		failPct := float64(acc.fails) / float64(acc.samples) * 100
		if err := db.UpsertSegQualityHist(s.DB, bucket, key.From, key.To, key.Target, avg, failPct, acc.samples); err != nil {
			log.Printf("autoswitch: upsert seg hist %v: %v", key, err)
		}
	}
}

// fastProbeHopTimeout bounds one hop of the fast chain probe. The
// generic probe primitive waits 10s; the fast check runs on the engine's
// decision path, so a dead hop must cost seconds, not 10s (M3).
const fastProbeHopTimeout = 3 * time.Second

// probeActiveChain runs the whole-chain probe for a rule's deployed hops
// (same shape as probeChainEndpoint) and feeds every hop result into the
// segment cache. Returns the segments it covered and whether every hop
// answered OK. Hops are probed concurrently (semaphore-capped, short
// per-hop timeout): this runs inside the engine's single goroutine, and
// the old serial shape cost hops x 10s of blocked engine time whenever
// agents stopped answering (M3). Results are folded into the segment
// cache in hop order after all probes settle, so one round is bounded
// by roughly one hop timeout regardless of chain length.
func (s *Server) probeActiveChain(r *db.Rule) (covered []segRef, allOK bool) {
	hops, err := db.ListRuleHops(s.DB, r.ID)
	if err != nil || len(hops) == 0 {
		return nil, true
	}
	now := time.Now().Unix()
	type hopResult struct {
		key segRef
		ok  bool
		lat int
	}
	results := make([]hopResult, len(hops))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, h := range hops {
		var key segRef
		if i+1 < len(hops) {
			key = segRef{From: h.NodeID, To: hops[i+1].NodeID}
		} else {
			key = segRef{From: h.NodeID, To: 0, Target: net.JoinHostPort(r.ExitHost, strconv.Itoa(r.ExitPort))}
		}
		target := net.JoinHostPort(h.TargetHost, strconv.Itoa(h.TargetPort))
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, h *db.RuleHop, key segRef, target string) {
			defer wg.Done()
			defer func() { <-sem }()
			var ok bool
			var lat int
			node, nerr := db.GetNode(s.DB, h.NodeID)
			if nerr == nil && node != nil && node.NodeType == "self" {
				start := time.Now()
				conn, derr := dialPublicTarget(target)
				if derr == nil {
					conn.Close()
					ok = true
					lat = int(time.Since(start).Milliseconds())
				}
			} else if s.Hub != nil {
				ack, perr := s.Hub.SendProbeTimeout(h.NodeID, target, fastProbeHopTimeout)
				if perr == nil && ack.OK {
					ok = true
					lat = ack.Latency
				}
			}
			results[i] = hopResult{key: key, ok: ok, lat: lat}
		}(i, h, key, target)
	}
	wg.Wait()
	allOK = true
	for _, res := range results {
		if !res.ok {
			allOK = false
		}
		s.applySegSample(res.key, res.ok, res.lat, now)
		covered = append(covered, res.key)
	}
	return covered, allOK
}

// currentLogicalVias returns the rule's live logical chain. Rules created
// through the current UI always carry via_node_ids; legacy hops-style
// creations leave it empty while rule_hops hold the real path — derive the
// logical sequence from the deployed hops' segment ids in that case.
func (s *Server) currentLogicalVias(r *db.Rule) []int64 {
	if len(r.ViaNodeIDs) > 0 {
		return r.ViaNodeIDs
	}
	hops, err := db.ListRuleHops(s.DB, r.ID)
	if err != nil {
		return r.ViaNodeIDs
	}
	var out []int64
	seen := map[int64]bool{}
	for _, h := range hops {
		v := h.ViaNodeID
		if v == 0 || v == r.NodeID || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// --- chain evaluation -------------------------------------------------------

type segEvalView struct {
	From   int64  `json:"from_node_id"`
	To     int64  `json:"to_node_id"`
	Target string `json:"target,omitempty"`
	Known  bool   `json:"known"`
	// Measured is true only when real probe samples back the numbers.
	// A segment can be Known without being Measured (endpoint offline:
	// graded down from hub state, ewma_ms is meaningless and must not be
	// rendered as a latency).
	Measured bool    `json:"measured"`
	Score    *int    `json:"score,omitempty"`
	Grade    string  `json:"grade"`
	EwmaMs   float64 `json:"ewma_ms"`
	FailRate float64 `json:"fail_rate"`
}

type chainEval struct {
	Chain       *db.LineGroupChain
	Hops        []db.HopInput
	Segs        []segEvalView
	Score       *int
	Grade       string // smooth|normal|congested|down|unknown
	Coarse      bool
	Feasible    bool
	BlockReason string
	NodesDown   bool // any logical node on the chain is down/disabled/missing
	ExitLegDown bool
}

func (s *Server) evaluateChain(r *db.Rule, c *db.LineGroupChain, nodes map[int64]*db.Node, segCache map[segRef]*db.SegQuality, now int64) *chainEval {
	ev := &chainEval{Chain: c, Grade: "unknown", Feasible: true}
	udpOnly := r.Proto == "udp"

	// Logical node sanity (entry + vias): existence + disabled.
	logical := append([]int64{r.NodeID}, c.ViaNodeIDs...)
	for _, nid := range logical {
		n := nodes[nid]
		if n == nil {
			ev.Feasible = false
			ev.BlockReason = fmt.Sprintf("节点 %d 不存在", nid)
			ev.NodesDown = true
			return ev
		}
		if n.Disabled {
			ev.Feasible = false
			ev.BlockReason = fmt.Sprintf("节点 %s 已禁用", n.Name)
			ev.NodesDown = true
			return ev
		}
	}

	hops, _, err := s.hopsForChain(r.NodeID, c.ViaNodeIDs, "", "")
	if err != nil {
		ev.Feasible = false
		ev.BlockReason = err.Error()
		return ev
	}
	ev.Hops = hops

	if udpOnly {
		// No TCP probe can measure a UDP chain; only node liveness counts.
		down := false
		for _, nid := range logical {
			if s.engineNodeDown(nodes[nid], now) {
				down = true
			}
		}
		ev.NodesDown = down
		if down {
			ev.Grade = "down"
			ev.Feasible = false
			ev.BlockReason = "链上节点离线"
		}
		return ev
	}

	segs := chainSegments(r, hops)
	minScore := -1
	anyKnown := false
	anyUnknown := false
	hard := false
	for _, key := range segs {
		from := nodes[key.From]
		fromDown := s.engineNodeDown(from, now)
		toDown := false
		if !key.exitLeg() {
			toDown = s.engineNodeDown(nodes[key.To], now)
		}
		q := segCache[key]
		sc, known, isHard := segScoreOf(q, fromDown, toDown)
		sv := segEvalView{From: key.From, To: key.To, Target: key.Target, Known: known}
		if q != nil {
			sv.EwmaMs = q.EwmaMs
			sv.FailRate = q.FailRate
			sv.Measured = q.Samples > 0 && q.LastOKAt > 0
		}
		if known {
			sv.Score = &sc
			sv.Grade = gradeOf(sc)
			if isHard {
				sv.Grade = "down"
			}
			anyKnown = true
			if minScore < 0 || sc < minScore {
				minScore = sc
			}
		} else {
			sv.Grade = "unknown"
			anyUnknown = true
		}
		if isHard {
			hard = true
			if key.exitLeg() {
				ev.ExitLegDown = true
			}
		}
		ev.Segs = append(ev.Segs, sv)
	}
	// Physical-node liveness feeds NodesDown for the hard track's node leg.
	for _, h := range hops {
		if s.engineNodeDown(nodes[h.NodeID], now) {
			ev.NodesDown = true
		}
	}
	ev.Coarse = anyUnknown
	if hard {
		ev.Grade = "down"
		sc := 0
		ev.Score = &sc
		ev.Feasible = false
		ev.BlockReason = "链路不通"
		return ev
	}
	if anyKnown {
		ev.Score = &minScore
		ev.Grade = gradeOf(minScore)
	}
	return ev
}

// --- engine loop ------------------------------------------------------------

func (s *Server) autoswitchLoop() {
	if s.aswRuntime == nil {
		s.asw()
	}
	s.asw().mu.Lock()
	s.aswRuntime.startedAt = time.Now().Unix()
	s.asw().mu.Unlock()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopAutoswitch:
			return
		case <-ticker.C:
			cfg := s.autoswitchCfg()
			now := time.Now().Unix()
			// The fast offline check feeds the hard-track decision, so it
			// stays gated: with the switch off nothing may decide.
			if cfg.Enabled {
				s.aswFastOfflineCheck(cfg, now)
			}
			rt := s.asw()
			rt.mu.Lock()
			last := rt.lastCycle
			rt.mu.Unlock()
			if now-last >= int64(cfg.IntervalS) {
				rt.mu.Lock()
				rt.lastCycle = now
				rt.mu.Unlock()
				s.aswCycle(cfg, now)
			}
		}
	}
}

// aswFastOfflineCheck is the fast hard-track leg: a node on an active chain
// going offline must not wait for the next full sampling cycle. It only
// looks at liveness (already debounced by the 60s last_seen grace), never
// at probe scores.
func (s *Server) aswFastOfflineCheck(cfg autoswitchConfig, now int64) {
	groups, err := db.ListLineGroups(s.DB)
	if err != nil || len(groups) == 0 {
		return
	}
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		return
	}
	nodeByID := buildMap(nodes, func(n *db.Node) int64 { return n.ID })
	for _, g := range groups {
		if g.Mode != "auto" || g.Drift {
			continue
		}
		r, err := db.GetRule(s.DB, g.RuleID)
		if err != nil || r == nil || r.Disabled {
			continue
		}
		logical := append([]int64{r.NodeID}, s.currentLogicalVias(r)...)
		down := false
		for _, nid := range logical {
			if s.engineNodeDown(nodeByID[nid], now) {
				down = true
				break
			}
		}
		if !down {
			continue
		}
		lock := s.asw().groupLock(g.ID)
		if !lock.TryLock() {
			continue
		}
		s.aswDecideGroup(cfg, g, now, nil)
		lock.Unlock()
	}
}

// aswCycle is one full sampling round, plus — only when the master
// switch is on — the per-group evaluation + decision round. Sampling is
// deliberately not gated by cfg.Enabled (v0.26.1 decoupling): with the
// switch off this function must still sample, and must never reach a
// decision or a switch.
func (s *Server) aswCycle(cfg autoswitchConfig, now int64) {
	groups, err := db.ListLineGroups(s.DB)
	groupsOK := err == nil
	if err != nil {
		log.Printf("autoswitch: list line groups: %v", err)
		groups = nil
	}
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		log.Printf("autoswitch: list nodes: %v", err)
		return
	}
	allRules, err := db.ListAllRules(s.DB)
	rulesOK := err == nil
	if err != nil {
		log.Printf("autoswitch: list rules: %v", err)
		allRules = nil
	}
	s.reconcileNodeOnline(nodes)
	nodeByID := buildMap(nodes, func(n *db.Node) int64 { return n.ID })

	rules := map[int64]*db.Rule{}
	for _, g := range groups {
		if r, err := db.GetRule(s.DB, g.RuleID); err == nil && r != nil {
			rules[g.ID] = r
		}
	}

	// 1) Whole-chain probes for active chains feed the segment cache with
	// fully-measured samples; the sampler below skips what they covered.
	coveredSegs := map[segRef]bool{}
	for _, g := range groups {
		r := rules[g.ID]
		if r == nil || r.Disabled || r.Proto == "udp" {
			continue
		}
		covered, _ := s.probeActiveChain(r)
		for _, k := range covered {
			coveredSegs[k] = true
		}
	}

	// 2) Segment sampling for everything not covered above, deduplicated,
	// rotated, concurrency 4, with a hard deadline of half the cycle so a
	// slow round never starves the next one. The set holds the group
	// candidates' segments plus — since v0.26.1 — the deployed segments of
	// every enabled rule, grouped or not, so the topology page shows live
	// segment latencies for plain rules too. Everything goes through the
	// same deduped sampler, so widening the scope does not widen the
	// per-round probe budget machinery.
	segSet := map[segRef]bool{}
	segGroups := map[segRef][]int64{}
	for _, g := range groups {
		r := rules[g.ID]
		if r == nil || r.Proto == "udp" {
			continue
		}
		chains, err := db.ListLineGroupChains(s.DB, g.ID)
		if err != nil {
			continue
		}
		for _, c := range chains {
			hops, _, err := s.hopsForChain(r.NodeID, c.ViaNodeIDs, "", "")
			if err != nil {
				continue
			}
			for _, key := range chainSegments(r, hops) {
				segSet[key] = true
				segGroups[key] = append(segGroups[key], g.ID)
			}
		}
	}
	deployedSegs := map[segRef]bool{}
	for _, r := range allRules {
		if r.Disabled || r.Proto == "udp" {
			continue
		}
		hops, err := db.ListRuleHops(s.DB, r.ID)
		if err != nil || len(hops) == 0 {
			continue
		}
		hopInputs := make([]db.HopInput, 0, len(hops))
		for _, h := range hops {
			hopInputs = append(hopInputs, db.HopInput{NodeID: h.NodeID, ViaNodeID: h.ViaNodeID})
		}
		for _, key := range chainSegments(r, hopInputs) {
			segSet[key] = true
			deployedSegs[key] = true
		}
	}
	keys := make([]segRef, 0, len(segSet))
	for k := range segSet {
		if coveredSegs[k] {
			continue
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].From != keys[j].From {
			return keys[i].From < keys[j].From
		}
		if keys[i].To != keys[j].To {
			return keys[i].To < keys[j].To
		}
		return keys[i].Target < keys[j].Target
	})
	if len(keys) > 0 {
		rt := s.asw()
		rt.mu.Lock()
		start := rt.cursor % len(keys)
		rt.cursor = start + 1
		rt.mu.Unlock()
		rotated := append(append([]segRef{}, keys[start:]...), keys[:start]...)
		deadline := time.Now().Add(time.Duration(maxInt(10, cfg.IntervalS/2)) * time.Second)
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for _, key := range rotated {
			if time.Now().After(deadline) {
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(key segRef) {
				defer wg.Done()
				defer func() { <-sem }()
				ok, lat, _, wasSampled := s.probeSegment(key)
				if wasSampled {
					s.applySegSample(key, ok, lat, time.Now().Unix())
				}
			}(key)
		}
		wg.Wait()
	}
	s.flushSegHist()

	// 2b) Segment degradation alerts run off the same fresh samples and,
	// like the sampler, are NOT gated by the master switch: a segment that
	// stays bad raises one alert even when auto-switching is off.
	for k := range coveredSegs {
		deployedSegs[k] = true
	}
	s.segAlertScan(cfg, now, nodeByID, deployedSegs, segGroups)

	// Prune in-memory engine state for groups and segments that no
	// longer exist (L-A2): without this the runtime maps grow forever
	// across group deletions and chain edits. Only prune on a cycle
	// whose group/rule listings succeeded — a transient list error
	// must not wipe live state.
	if groupsOK && rulesOK {
		liveGroups := make(map[int64]bool, len(groups))
		for _, g := range groups {
			liveGroups[g.ID] = true
		}
		liveSegs := make(map[segRef]bool, len(segSet)+len(coveredSegs))
		for k := range segSet {
			liveSegs[k] = true
		}
		for k := range coveredSegs {
			liveSegs[k] = true
		}
		s.asw().pruneStale(liveGroups, liveSegs)
	}

	// 3) Decisions are the only gated part: with the master switch off the
	// round ends here — samples and scores are fresh, nothing is decided
	// and no chain is ever switched.
	if !cfg.Enabled {
		return
	}
	segRows, err := db.ListSegQuality(s.DB)
	if err != nil {
		log.Printf("autoswitch: list seg quality: %v", err)
		return
	}
	segCache := map[segRef]*db.SegQuality{}
	for _, q := range segRows {
		segCache[segRef{From: q.FromNodeID, To: q.ToNodeID, Target: q.Target}] = q
	}
	for _, g := range groups {
		lock := s.asw().groupLock(g.ID)
		lock.Lock()
		s.aswDecideGroup(cfg, g, now, segCache)
		lock.Unlock()
	}
	_ = nodeByID
}

// aswDecideGroup evaluates one group and, for auto groups, runs the
// dual-track decision. Caller must hold the group lock. segCache may be nil
// (fast path), in which case it is loaded here.
func (s *Server) aswDecideGroup(cfg autoswitchConfig, g *db.LineGroup, now int64, segCache map[segRef]*db.SegQuality) {
	rt := s.asw()
	r, err := db.GetRule(s.DB, g.RuleID)
	if err != nil || r == nil {
		return
	}
	// Re-read the group: mode/active may have changed since the cycle began.
	if fresh, err := db.GetLineGroup(s.DB, g.ID); err == nil && fresh != nil {
		g = fresh
	}
	chains, err := db.ListLineGroupChains(s.DB, g.ID)
	if err != nil || len(chains) == 0 {
		return
	}
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		return
	}
	nodeByID := buildMap(nodes, func(n *db.Node) int64 { return n.ID })
	if segCache == nil {
		segCache = map[segRef]*db.SegQuality{}
		if rows, err := db.ListSegQuality(s.DB); err == nil {
			for _, q := range rows {
				segCache[segRef{From: q.FromNodeID, To: q.ToNodeID, Target: q.Target}] = q
			}
		}
	}

	// Drift: the rule's live via list no longer matches the active
	// candidate — a human edited the chain. Pause automation for this
	// group; never silently overwrite the manual edit.
	var active *db.LineGroupChain
	for _, c := range chains {
		if c.ID == g.ActiveChain {
			active = c
		}
	}
	if active == nil {
		// The active pointer dangles (its chain row is gone — only
		// reachable if a delete raced a switch). Go visibly dormant
		// instead of silently skipping every cycle: drift pauses
		// automation and the operator can re-point the group by
		// adopting the live chain or switching manually.
		if !g.Drift {
			_ = db.SetLineGroupDrift(s.DB, g.ID, true)
		}
		rt.setSuppress(g.ID, "生效候选不存在，自动切换已暂停，请手动指定候选", now)
		return
	}
	drift := !db.ViasEqual(s.currentLogicalVias(r), active.ViaNodeIDs)
	if drift != g.Drift {
		_ = db.SetLineGroupDrift(s.DB, g.ID, drift)
		g.Drift = drift
	}

	evals := make(map[int64]*chainEval, len(chains))
	for _, c := range chains {
		ev := s.evaluateChain(r, c, nodeByID, segCache, now)
		evals[c.ID] = ev
		if err := db.UpdateChainScore(s.DB, c.ID, ev.Score, ev.Grade, ev.Coarse, now); err != nil {
			log.Printf("autoswitch: update chain score %d: %v", c.ID, err)
		}
	}
	activeEv := evals[g.ActiveChain]

	st := rt.groupState(g.ID)
	if !st.seeded {
		st.seeded = true
		st.lastSwitchAt = g.LastSwitchAt
		if latest, err := db.LatestSwitchLog(s.DB, g.ID); err == nil && latest != nil {
			st.lastReason = latest.Reason
			if latest.At > st.lastSwitchAt {
				st.lastSwitchAt = latest.At
			}
		}
	}

	if g.Mode != "auto" || g.Drift || r.Disabled {
		switch {
		case g.Drift:
			rt.setSuppress(g.ID, "链已被手动修改，自动切换已暂停", now)
		case r.Disabled:
			rt.setSuppress(g.ID, "规则已停用", now)
		default:
			rt.setSuppress(g.ID, "线路组已锁定", now)
		}
		st.hardCycles = 0
		st.congestCycles = 0
		return
	}

	// Exit failure: the exit leg is down from every candidate's tail — the
	// exit itself is dead, switching cannot help.
	exitDown := activeEv.ExitLegDown
	if exitDown {
		for _, c := range chains {
			if c.ID == g.ActiveChain {
				continue
			}
			if !evals[c.ID].ExitLegDown {
				exitDown = false
				break
			}
		}
	}
	if exitDown {
		if !st.exitDown {
			st.exitDown = true
			s.sendLineGroupAlert("line_group_exit_down", g, r, "全部候选链的出口腿均探测失败，判定出口故障，未执行切换")
		}
		rt.setSuppress(g.ID, "出口异常：全部候选出口腿不通", now)
		return
	}
	st.exitDown = false

	// --- hard track ---
	probeDown := activeEv.Grade == "down"
	if probeDown {
		st.hardCycles++
	} else {
		st.hardCycles = 0
	}
	hardFire := activeEv.NodesDown || st.hardCycles >= 2
	if hardFire {
		target := bestHardTarget(evals, g.ActiveChain)
		if target == nil {
			if !rt.alertedLatch("nocand:" + strconv.FormatInt(g.ID, 10)) {
				s.sendLineGroupAlert("line_group_no_candidate", g, r, "当前链硬故障，但全部候选均不可行，未执行切换")
			}
			rt.setSuppress(g.ID, "硬故障但无可行候选", now)
			return
		}
		rt.clearAlerted("nocand:" + strconv.FormatInt(g.ID, 10))
		if limited, why := s.aswRateLimited(cfg, now); limited {
			rt.setSuppress(g.ID, why, now)
			return
		}
		if st.lastReason == "hard_fail" && now-st.lastSwitchAt < int64(cfg.HardCooldownS) {
			rt.setSuppress(g.ID, "硬切换冷却中", now)
			return
		}
		res, err := s.execSwitchLocked(g.ID, target.Chain.ID, "hard_fail", "system", active.ViaNodeIDs)
		if err != nil {
			if errors.Is(err, errSwitchStaleChain) {
				// The chain was hand-edited after this cycle's snapshot:
				// go drift-dormant instead of overwriting the edit (N-A2).
				_ = db.SetLineGroupDrift(s.DB, g.ID, true)
				rt.setSuppress(g.ID, "链已被手动修改，自动切换已暂停", now)
				return
			}
			rt.setSuppress(g.ID, "切换执行失败："+err.Error(), now)
			log.Printf("autoswitch: hard switch group %d -> chain %d: %v", g.ID, target.Chain.ID, err)
			return
		}
		st.lastSwitchAt = now
		st.lastReason = "hard_fail"
		st.hardCycles = 0
		st.congestCycles = 0
		rt.setSuppress(g.ID, "", now)
		_ = res
		return
	}

	// --- quality track ---
	congested := activeEv.Grade == "congested"
	if congested {
		st.congestCycles++
	} else {
		st.congestCycles = 0
	}
	if !congested {
		rt.setSuppress(g.ID, "", now)
		return
	}
	if st.congestCycles < cfg.ConfirmCycles {
		rt.setSuppress(g.ID, fmt.Sprintf("质量劣化确认中（%d/%d 周期）", st.congestCycles, cfg.ConfirmCycles), now)
		return
	}
	if now-g.LastSwitchAt < int64(cfg.MinDwellS) {
		rt.setSuppress(g.ID, "最小驻留未到", now)
		return
	}
	if st.lastReason == "quality" && now-st.lastSwitchAt < int64(cfg.CooldownS) {
		rt.setSuppress(g.ID, "质量切换冷却中", now)
		return
	}
	if n, err := db.CountGroupQualitySwitchesSince(s.DB, g.ID, now-86400); err == nil && n >= 4 {
		// Circuit breaker: quality switching is flapping — pin the group
		// and tell the operator instead of paying switch costs forever.
		_ = db.UpdateLineGroupMode(s.DB, g.ID, "pinned")
		if !rt.alertedLatch("fused:" + strconv.FormatInt(g.ID, 10)) {
			s.sendLineGroupAlert("line_group_fused", g, r, "24 小时内质量切换已达 4 次，线路组已自动锁定当前链，请人工检查")
		}
		rt.setSuppress(g.ID, "质量切换熔断：已自动锁定", now)
		return
	}
	target := bestQualityTarget(evals, g.ActiveChain)
	if target == nil {
		rt.setSuppress(g.ID, "无实测候选可切", now)
		return
	}
	if activeEv.Score == nil || *target.Score < *activeEv.Score+cfg.Margin {
		rt.setSuppress(g.ID, "分数裕度不足", now)
		return
	}
	if limited, why := s.aswRateLimited(cfg, now); limited {
		rt.setSuppress(g.ID, why, now)
		return
	}
	if _, err := s.execSwitchLocked(g.ID, target.Chain.ID, "quality", "system", active.ViaNodeIDs); err != nil {
		if errors.Is(err, errSwitchStaleChain) {
			_ = db.SetLineGroupDrift(s.DB, g.ID, true)
			rt.setSuppress(g.ID, "链已被手动修改，自动切换已暂停", now)
			return
		}
		rt.setSuppress(g.ID, "切换执行失败："+err.Error(), now)
		log.Printf("autoswitch: quality switch group %d -> chain %d: %v", g.ID, target.Chain.ID, err)
		return
	}
	st.lastSwitchAt = now
	st.lastReason = "quality"
	st.congestCycles = 0
	rt.setSuppress(g.ID, "", now)
}

// bestHardTarget picks the highest-scored feasible candidate for a hard
// switch; coarse (partly unknown) candidates are allowed, fully unknown
// ones only when nothing scored exists.
func bestHardTarget(evals map[int64]*chainEval, activeID int64) *chainEval {
	var best, bestUnknown *chainEval
	for id, ev := range evals {
		if id == activeID || !ev.Feasible {
			continue
		}
		if ev.Score == nil {
			if bestUnknown == nil {
				bestUnknown = ev
			}
			continue
		}
		if best == nil || *ev.Score > *best.Score {
			best = ev
		}
	}
	if best != nil {
		return best
	}
	return bestUnknown
}

// bestQualityTarget picks the highest-scored fully-measured feasible
// candidate; coarse or unscored candidates never qualify for quality
// switches (never trade a measured chain for an unmeasured one).
func bestQualityTarget(evals map[int64]*chainEval, activeID int64) *chainEval {
	var best *chainEval
	for id, ev := range evals {
		if id == activeID || !ev.Feasible || ev.Coarse || ev.Score == nil {
			continue
		}
		if best == nil || *ev.Score > *best.Score {
			best = ev
		}
	}
	return best
}

func (s *Server) aswRateLimited(cfg autoswitchConfig, now int64) (bool, string) {
	if n, err := db.CountSwitchesSince(s.DB, now-60); err == nil && n >= cfg.RatePerMin {
		return true, "全局切换限速（每分钟）"
	}
	if n, err := db.CountSwitchesSince(s.DB, now-3600); err == nil && n >= cfg.RatePerHour {
		return true, "全局切换限速（每小时）"
	}
	return false, ""
}

func (rt *autoswitchRuntime) alertedLatch(key string) bool {
	rt.mu.Lock()
	if rt.alerted[key] {
		rt.mu.Unlock()
		return true
	}
	rt.alerted[key] = true
	rt.mu.Unlock()
	// Fuse latches survive restarts (v0.26.8): a group that already fused
	// and told the operator must not re-tell after a panel restart.
	if rt.persistFn != nil && strings.HasPrefix(key, "fused:") {
		rt.persistFn("latch|"+key, "1")
	}
	return false
}

func (rt *autoswitchRuntime) clearAlerted(key string) {
	rt.mu.Lock()
	delete(rt.alerted, key)
	rt.mu.Unlock()
	if rt.unpersistFn != nil && strings.HasPrefix(key, "fused:") {
		rt.unpersistFn("latch|" + key)
	}
}

// sendLineGroupAlert posts one group event through the node-alert channels
// (webhook / Telegram) with the same settings and guarded transport.
func (s *Server) sendLineGroupAlert(event string, g *db.LineGroup, r *db.Rule, detail string) {
	webhook, _ := db.GetSetting(s.DB, "alert_webhook_url")
	token, _ := db.GetSettingSecret(s.DB, "alert_telegram_bot_token")
	chat, _ := db.GetSetting(s.DB, "alert_telegram_chat_id")
	webhook = strings.TrimSpace(webhook)
	token = strings.TrimSpace(token)
	chat = strings.TrimSpace(chat)
	if webhook == "" && (token == "" || chat == "") {
		return
	}
	// Stamp the group's last alert time: segment degradation alerts for
	// segments of this group stand down while a group alert is fresh, so
	// one incident doesn't reach the admin twice.
	rt := s.asw()
	rt.mu.Lock()
	rt.groupAlertAt[g.ID] = time.Now().Unix()
	rt.mu.Unlock()
	name := g.Name
	if name == "" {
		name = r.Name
	}
	ev := nodeAlert{
		Event:  event,
		NodeID: r.NodeID,
		Name:   name,
		Detail: detail,
		At:     time.Now().Unix(),
	}
	ev.Text = ev.text()
	ctx, cancel := context.WithTimeout(context.Background(), nodeAlertHTTPTimeout*2)
	defer cancel()
	if err := postNodeAlerts(ctx, webhook, token, chat, []nodeAlert{ev}); err != nil {
		log.Printf("autoswitch: alert %s group %d: %v", event, g.ID, err)
	}
}

// --- segment degradation alerts -------------------------------------------

// segLabel renders a segment the way an admin thinks about it:
// "入口 → 中转" for a node pair, "中转 → 出口 host:port" for the exit leg.
func (s *Server) segLabel(key segRef, nodes map[int64]*db.Node) string {
	name := func(id int64) string {
		if n := nodes[id]; n != nil && n.Name != "" {
			return n.Name
		}
		return fmt.Sprintf("节点 %d", id)
	}
	if key.exitLeg() {
		return fmt.Sprintf("%s → 出口 %s", name(key.From), key.Target)
	}
	return fmt.Sprintf("%s → %s", name(key.From), name(key.To))
}

// segAlertScan runs once per sampling cycle over the deployed segments.
// A segment graded congested or down for SegAlertCycles consecutive cycles
// raises exactly one alert (then cools down for SegAlertCooldownS); when it
// measurably recovers, one recovery alert follows. Segments covered by a
// fresh group-level alert stand down — the group alert already told the
// admin about the same incident. State is persisted (v0.26.8): an ongoing
// incident does not re-alert after a panel restart, the cooldown keeps
// counting from the persisted alert time, and a recovery after a restart
// still sends its recovery alert.
func (s *Server) segAlertScan(cfg autoswitchConfig, now int64, nodes map[int64]*db.Node, deployed map[segRef]bool, segGroups map[segRef][]int64) {
	rt := s.asw()
	if !rt.segLoaded {
		rt.segLoaded = true
		s.loadSegAlertStates(rt)
	}
	rt.mu.Lock()
	for key := range rt.segAlerts {
		if !deployed[key] || !cfg.SegAlertEnabled {
			delete(rt.segAlerts, key)
			if rt.unpersistFn != nil {
				rt.unpersistFn(segAlertStateKey(key))
			}
		}
	}
	rt.mu.Unlock()
	if !cfg.SegAlertEnabled {
		return
	}
	for key := range deployed {
		q, _ := db.GetSegQuality(s.DB, key.From, key.To, key.Target)
		fromDown := s.engineNodeDown(nodes[key.From], now)
		toDown := false
		if !key.exitLeg() {
			toDown = s.engineNodeDown(nodes[key.To], now)
		}
		score, known, hard := segScoreOf(q, fromDown, toDown)
		grade := ""
		if known {
			grade = gradeOf(score)
			if hard {
				grade = "down"
			}
		}
		bad := grade == "congested" || grade == "down"

		rt.mu.Lock()
		st := rt.segAlerts[key]
		if st == nil {
			st = &segAlertState{}
			rt.segAlerts[key] = st
		}
		before := *st
		var fire, recovered bool
		var since int64
		if bad {
			if st.badCycles == 0 {
				st.since = now
			}
			st.badCycles++
			since = st.since
			if st.badCycles >= cfg.SegAlertCycles && (!st.alerted || now-st.alertedAt >= int64(cfg.SegAlertCooldownS)) {
				covered := false
				for _, gid := range segGroups[key] {
					if at := rt.groupAlertAt[gid]; at > 0 && now-at < int64(cfg.SegAlertCooldownS) {
						covered = true
					}
				}
				if !covered {
					fire = true
					st.alerted = true
					st.alertedAt = now
				}
			}
		} else {
			if st.alerted && known {
				recovered = true
			}
			st.badCycles = 0
			st.alerted = false
			st.since = 0
		}
		changed := *st != before
		rt.mu.Unlock()
		if changed {
			s.persistSegAlert(key, st)
		}

		if fire {
			// q may be nil here: a never-sampled segment whose endpoint
			// is offline grades "down" from hub state alone (the
			// recovered branch below already guards for this).
			var failRate, ewmaMs, baselineMs float64
			if q != nil {
				failRate, ewmaMs, baselineMs = q.FailRate, q.EwmaMs, q.BaselineMs
			}
			label := s.segLabel(key, nodes)
			mins := maxInt(1, int((now-since)/60))
			var detail string
			if grade == "down" {
				detail = fmt.Sprintf("%s 持续不通：探测失败率 %d%%，已持续约 %d 分钟", label, int(failRate*100), mins)
			} else {
				detail = fmt.Sprintf("%s 持续拥挤：当前延迟 %dms（基线 %dms），失败率 %d%%，已持续约 %d 分钟",
					label, int(ewmaMs), int(baselineMs), int(failRate*100), mins)
			}
			s.sendSegAlert("seg_degraded", key, detail)
		}
		if recovered {
			label := s.segLabel(key, nodes)
			detail := fmt.Sprintf("%s 已恢复正常", label)
			if q != nil && q.EwmaMs > 0 {
				detail = fmt.Sprintf("%s 已恢复正常：当前延迟 %dms，失败率 %d%%", label, int(q.EwmaMs), int(q.FailRate*100))
			}
			s.sendSegAlert("seg_recovered", key, detail)
		}
	}
}

// sendSegAlert posts one segment event through the node-alert channels,
// with the same settings and guarded transport as group alerts.
func (s *Server) sendSegAlert(event string, key segRef, detail string) {
	webhook, _ := db.GetSetting(s.DB, "alert_webhook_url")
	token, _ := db.GetSettingSecret(s.DB, "alert_telegram_bot_token")
	chat, _ := db.GetSetting(s.DB, "alert_telegram_chat_id")
	webhook = strings.TrimSpace(webhook)
	token = strings.TrimSpace(token)
	chat = strings.TrimSpace(chat)
	if webhook == "" && (token == "" || chat == "") {
		return
	}
	ev := nodeAlert{Event: event, NodeID: key.From, Detail: detail, At: time.Now().Unix()}
	ev.Text = ev.text()
	ctx, cancel := context.WithTimeout(context.Background(), nodeAlertHTTPTimeout*2)
	defer cancel()
	if err := postNodeAlerts(ctx, webhook, token, chat, []nodeAlert{ev}); err != nil {
		log.Printf("autoswitch: seg alert %s %v: %v", event, key, err)
	}
}

// aswRetestGroup samples one group's segments and its active chain right
// now, then re-evaluates and persists scores. Used by the manual
// "立即重测" action; rate limiting lives in the handler.
func (s *Server) aswRetestGroup(g *db.LineGroup) error {
	r, err := db.GetRule(s.DB, g.RuleID)
	if err != nil || r == nil {
		return fmt.Errorf("规则不存在")
	}
	if r.Proto != "udp" {
		s.probeActiveChain(r)
		chains, err := db.ListLineGroupChains(s.DB, g.ID)
		if err != nil {
			return err
		}
		seen := map[segRef]bool{}
		for _, c := range chains {
			hops, _, err := s.hopsForChain(r.NodeID, c.ViaNodeIDs, "", "")
			if err != nil {
				continue
			}
			for _, key := range chainSegments(r, hops) {
				if seen[key] {
					continue
				}
				seen[key] = true
				ok, lat, _, sampled := s.probeSegment(key)
				if sampled {
					s.applySegSample(key, ok, lat, time.Now().Unix())
				}
			}
		}
		s.flushSegHist()
	}
	lock := s.asw().groupLock(g.ID)
	lock.Lock()
	defer lock.Unlock()
	// Evaluation only: a retest refreshes samples and scores but never
	// triggers a switch by itself — decisions stay with the engine cycle.
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		return err
	}
	nodeByID := buildMap(nodes, func(n *db.Node) int64 { return n.ID })
	segCache := map[segRef]*db.SegQuality{}
	if rows, err := db.ListSegQuality(s.DB); err == nil {
		for _, q := range rows {
			segCache[segRef{From: q.FromNodeID, To: q.ToNodeID, Target: q.Target}] = q
		}
	}
	chains, err := db.ListLineGroupChains(s.DB, g.ID)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	for _, c := range chains {
		ev := s.evaluateChain(r, c, nodeByID, segCache, now)
		if err := db.UpdateChainScore(s.DB, c.ID, ev.Score, ev.Grade, ev.Coarse, now); err != nil {
			return err
		}
	}
	return nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// --- settings surface ---------------------------------------------------------

// userTopologyEnabled reports whether non-admin users may see the network
// topology (portal entry, page and API). Default on: the setting only
// disables it when explicitly stored as "0". The admin side is never gated.
func (s *Server) userTopologyEnabled() bool {
	v, _ := db.GetSetting(s.DB, "user_topology_enabled")
	return v != "0"
}

type autoswitchSettingsIn struct {
	Enabled             *bool `json:"enabled"`
	UserTopologyEnabled *bool `json:"user_topology_enabled"`
	SegAlertEnabled     *bool `json:"seg_alert_enabled"`
	SegAlertCycles      *int  `json:"seg_alert_cycles"`
	SegAlertCooldownS   *int  `json:"seg_alert_cooldown_s"`
	IntervalS           *int  `json:"probe_interval_s"`
	Margin              *int  `json:"margin"`
	ConfirmCycles       *int  `json:"confirm_cycles"`
	MinDwellS           *int  `json:"min_dwell_s"`
	CooldownS           *int  `json:"cooldown_s"`
	HardCooldownS       *int  `json:"hard_cooldown_s"`
	MaxChains           *int  `json:"max_chains"`
	RatePerMin          *int  `json:"rate_per_min"`
	RatePerHour         *int  `json:"rate_per_hour"`
}

func (s *Server) autoswitchSettingsView() map[string]any {
	c := s.autoswitchCfg()
	return map[string]any{
		"enabled": c.Enabled, "user_topology_enabled": s.userTopologyEnabled(),
		"seg_alert_enabled": c.SegAlertEnabled, "seg_alert_cycles": c.SegAlertCycles,
		"seg_alert_cooldown_s": c.SegAlertCooldownS,
		"probe_interval_s":     c.IntervalS, "margin": c.Margin,
		"confirm_cycles": c.ConfirmCycles, "min_dwell_s": c.MinDwellS,
		"cooldown_s": c.CooldownS, "hard_cooldown_s": c.HardCooldownS,
		"max_chains": c.MaxChains, "rate_per_min": c.RatePerMin, "rate_per_hour": c.RatePerHour,
	}
}

func (s *Server) saveAutoswitchSettings(in *autoswitchSettingsIn) error {
	// Validate EVERY field first and stage all writes; only when the
	// whole submission is valid does anything reach the database, in a
	// single transaction. The old shape wrote the booleans (including
	// the master switch) before validating the numbers, so a rejected
	// save could silently turn auto-switching ON (M5).
	var writes [][2]string
	boolStr := func(b bool, on, off string) string {
		if b {
			return on
		}
		return off
	}
	if in.Enabled != nil {
		writes = append(writes, [2]string{"autoswitch_enabled", boolStr(*in.Enabled, "1", "")})
	}
	if in.UserTopologyEnabled != nil {
		writes = append(writes, [2]string{"user_topology_enabled", boolStr(*in.UserTopologyEnabled, "1", "0")})
	}
	if in.SegAlertEnabled != nil {
		writes = append(writes, [2]string{"seg_alert_enabled", boolStr(*in.SegAlertEnabled, "1", "0")})
	}
	fields := []struct {
		name string
		key  string
		val  *int
		lo   int
		hi   int
	}{
		{"探测周期", "autoswitch_probe_interval_s", in.IntervalS, 15, 120},
		{"切换裕度", "autoswitch_margin", in.Margin, 1, 100},
		{"确认周期", "autoswitch_confirm_cycles", in.ConfirmCycles, 1, 20},
		{"最小驻留秒数", "autoswitch_min_dwell_s", in.MinDwellS, 0, 86400},
		{"质量切换冷却秒数", "autoswitch_cooldown_s", in.CooldownS, 0, 86400},
		{"硬切换冷却秒数", "autoswitch_hard_cooldown_s", in.HardCooldownS, 0, 3600},
		{"每组候选上限", "autoswitch_max_chains", in.MaxChains, 2, 20},
		{"每分钟全局切换上限", "autoswitch_rate_per_min", in.RatePerMin, 1, 600},
		{"每小时全局切换上限", "autoswitch_rate_per_hour", in.RatePerHour, 1, 10000},
		{"段报警连续周期", "seg_alert_cycles", in.SegAlertCycles, 1, 20},
		{"段报警冷却秒数", "seg_alert_cooldown_s", in.SegAlertCooldownS, 60, 86400},
	}
	for _, f := range fields {
		if f.val == nil {
			continue
		}
		if *f.val < f.lo || *f.val > f.hi {
			return fmt.Errorf("%s 必须在 %d-%d 之间", f.name, f.lo, f.hi)
		}
		writes = append(writes, [2]string{f.key, strconv.Itoa(*f.val)})
	}
	if len(writes) == 0 {
		return nil
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, kv := range writes {
		if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES(?, ?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}
