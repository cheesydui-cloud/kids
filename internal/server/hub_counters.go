package server

import (
	"database/sql"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"nft/internal/db"
	"nft/internal/wsproto"
)

const (
	// lastSeenMinInterval skips last_seen writes that are closer together than
	// this. Agents ping about every 10s; nodeStaleOnlineTTL is 45s, so a write
	// every 20s still refreshes the heartbeat before a live node looks stale.
	lastSeenMinInterval = 20 * time.Second
	// counterSnapTTL bounds how long a structural counter lookup may be reused
	// even if a writer forgot to bump the data epoch.
	counterSnapTTL = 15 * time.Second
)

// accountedSample is one identity after same-key samples in a queued batch
// have been folded. Delta samples sum. Cumulative samples keep the newest
// kernel total and must not be added to a delta. sum* is what the legacy
// billing path and the speed cache add. last* is the newest sample, stored
// on rule_hops.last_bytes*.
type accountedSample struct {
	proto            string
	port             int
	hopKey           string
	cumulative       bool
	cumUp, cumDown   int64
	sumUp, sumDown   int64
	lastUp, lastDown int64
}

type counterSnap struct {
	epoch          int64
	loaded         time.Time
	hopMap         map[string]*db.RuleHop
	ruleMap        map[int64]*db.Rule
	multipliers    map[int64]float64
	segFirst       map[int64]map[int]int64
	exitSet        map[db.UserExitKey]bool
	maxPos         map[int64]int
	unidirectional bool
}

type counterSnapCache struct {
	mu     sync.Mutex
	byNode map[int64]*counterSnap
}

func (ac *agentConn) maybeTouchLastSeen(d *sql.DB) {
	now := time.Now().UnixNano()
	prev := ac.lastSeenUnix.Load()
	if prev != 0 && time.Duration(now-prev) < lastSeenMinInterval {
		return
	}
	if !ac.lastSeenUnix.CompareAndSwap(prev, now) {
		return
	}
	if err := db.TouchNodeLastSeen(d, ac.nodeID); err != nil {
		ac.lastSeenUnix.CompareAndSwap(now, prev)
		log.Printf("hub: TouchNodeLastSeen node %d: %v", ac.nodeID, err)
		return
	}
	// Keep the panel-observed egress fresh on the same throttle: the
	// source address of this live connection is the node's public NAT
	// identity (v0.26.7). Public IPv4 only, like the hello path.
	if publicIPv4(ac.connectIP) {
		if err := db.SetNodeEgressObserved(d, ac.nodeID, ac.connectIP, time.Now().Unix()); err != nil {
			log.Printf("hub: SetNodeEgressObserved node %d: %v", ac.nodeID, err)
		}
	}
}

// enqueueCounters folds samples and wakes the counter worker. It never
// blocks the reader. A cumulative sample and a legacy delta never share a
// slot: adding a kernel total to a delta would bill the absolute counter.
// Two cumulative samples for the same hop keep the later total.
func (ac *agentConn) enqueueCounters(samples []wsproto.CounterSample) {
	if len(samples) == 0 || ac.counterWake == nil {
		return
	}
	ac.counterMu.Lock()
	if ac.counterIndex == nil {
		ac.counterIndex = map[string]int{}
	}
	for _, s := range samples {
		key := counterSlotKey(s)
		if i, ok := ac.counterIndex[key]; ok {
			foldAccounted(&ac.counterPending[i], s)
			continue
		}
		ac.counterIndex[key] = len(ac.counterPending)
		slot := accountedSample{proto: s.Proto, port: s.ListenPort, hopKey: s.HopKey}
		foldAccounted(&slot, s)
		ac.counterPending = append(ac.counterPending, slot)
	}
	ac.counterMu.Unlock()
	select {
	case ac.counterWake <- struct{}{}:
	default:
	}
}

func (h *Hub) counterLoop(ac *agentConn) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("hub: counterLoop panic for node %d: %v", ac.nodeID, r)
			ac.signalClose()
		}
	}()
	var retry <-chan time.Time
	for {
		select {
		case <-ac.closed:
			_ = h.flushPendingCounters(ac)
			return
		case <-ac.counterWake:
		case <-retry:
			retry = nil
		}
		// A failed batch waits in the retry slot (audit E2); back off
		// briefly instead of spinning on a sick database.
		if err := h.flushPendingCounters(ac); err != nil && retry == nil {
			retry = time.After(2 * time.Second)
		}
	}
}

// flushPendingCounters applies queued batches strictly in arrival
// order. A batch whose ledger write fails is parked in the retry slot
// (audit E2) and the error returned: it is re-applied before any newer
// batch and never folded into one, so a transient database failure no
// longer silently drops traffic (the pre-fix code took the batch out
// of the queue, logged the error, and lost it — permanently for legacy
// delta samples).
func (h *Hub) flushPendingCounters(ac *agentConn) error {
	ac.counterFlushMu.Lock()
	defer ac.counterFlushMu.Unlock()
	for {
		ac.counterMu.Lock()
		fromRetry := len(ac.counterRetry) > 0
		var batch []accountedSample
		if fromRetry {
			batch = ac.counterRetry
		} else {
			batch = ac.counterPending
			ac.counterPending = nil
			ac.counterIndex = map[string]int{}
		}
		ac.counterMu.Unlock()
		if len(batch) == 0 {
			return nil
		}
		if err := h.applyBatch(ac.nodeID, batch); err != nil {
			if !fromRetry {
				ac.counterMu.Lock()
				ac.counterRetry = batch
				ac.counterMu.Unlock()
			}
			log.Printf("hub: node %d counter batch parked for retry: %v", ac.nodeID, err)
			return err
		}
		if fromRetry {
			ac.counterMu.Lock()
			ac.counterRetry = nil
			ac.counterMu.Unlock()
		}
	}
}

// resetDueCycles closes a quota window that has already elapsed before this
// batch is booked. The re-enable and re-push stay with that close: a user
// who was disabled only for quota comes back when the window rolls.
func (h *Hub) resetDueCycles(nodeID int64) {
	snap, err := h.loadCounterSnap(nodeID)
	if err != nil {
		log.Printf("hub: node %d cycle check: %v", nodeID, err)
		return
	}
	ownerSet := map[int64]bool{}
	for _, r := range snap.ruleMap {
		if r != nil && r.OwnerID.Valid {
			ownerSet[r.OwnerID.Int64] = true
		}
	}
	if len(ownerSet) == 0 {
		return
	}
	ownerIDs := make([]int64, 0, len(ownerSet))
	for id := range ownerSet {
		ownerIDs = append(ownerIDs, id)
	}
	loaded, err := db.GetUsersByIDs(h.DB, ownerIDs)
	if err != nil {
		log.Printf("hub: node %d cycle check: %v", nodeID, err)
		return
	}
	for uid, u := range loaded {
		if u == nil {
			continue
		}
		reset, err := db.CheckAndResetTrafficCycle(h.DB, u)
		if err != nil || !reset {
			continue
		}
		if u.Disabled && u.DisableReason.Valid && u.DisableReason.String == "流量超额" {
			_ = db.SetUserDisabled(h.DB, uid, false, "")
		}
		if nodes, err := db.DistinctUserNodes(h.DB, uid); err == nil && h.Redispatch != nil {
			go h.Redispatch(nodes)
		}
	}
}

// applyBatch sends cumulative samples through the ledger and keeps legacy
// delta samples on the existing billing path. A frame that carries both is
// billed only from the cumulative total. Ledger write failures are
// returned so the caller can park the batch for retry (audit E2);
// best-effort side writes (speed cache, legacy columns) keep their
// internal logging.
func (h *Hub) applyBatch(nodeID int64, batch []accountedSample) error {
	// Roll the window before the ledger write. Doing it afterwards would add
	// this sample and then zero the counter, so the new cycle would drop it.
	h.resetDueCycles(nodeID)
	var deltas []accountedSample
	var cums []accountedSample
	for _, s := range batch {
		if s.cumulative {
			cums = append(cums, s)
		} else {
			deltas = append(deltas, s)
		}
	}
	ledgerOnly := db.TrafficLedgerOnly(h.DB)
	if len(cums) > 0 {
		if err := h.applyCumulative(nodeID, cums); err != nil {
			return err
		}
	}
	if len(deltas) > 0 {
		if err := h.dualWriteLegacy(nodeID, deltas); err != nil {
			return err
		}
		// The ledger write above already notified quota. This pass only
		// keeps the speed cache in step with the same deltas.
		if ledgerOnly {
			h.accountSamples(nodeID, deltas, false)
		} else {
			h.applyAccounted(nodeID, deltas)
		}
	}
	return nil
}

// dualWriteLegacy copies an old delta frame into the ledger. A sample that
// has no hop_key is resolved by port and counted as a legacy fallback.
// The ledger write is additive because the agent already sent a delta.
func (h *Hub) dualWriteLegacy(nodeID int64, samples []accountedSample) error {
	now := time.Now()
	hour, ts := db.LedgerHour(now)
	in := db.ApplyLedgerInput{NodeID: nodeID, Hour: hour, HourTS: ts, SampleTS: now.Unix()}
	for _, s := range samples {
		sample := db.LedgerSample{
			HopKey: s.hopKey, Proto: s.proto, Port: s.port, Up: s.sumUp, Down: s.sumDown,
		}
		if s.hopKey == "" {
			sample.LegacyFallback = true
		}
		in.Samples = append(in.Samples, sample)
	}
	res, err := db.ApplyLedger(h.DB, in)
	if err != nil {
		return err
	}
	h.notifyQuota(nodeID, res.TouchedUserIDs)
	if res.LegacyFallback > 0 {
		log.Printf("hub: node %d legacy port fallback on %d sample(s)", nodeID, res.LegacyFallback)
	}
	h.logShadow(nodeID, samples, res.LegacyFallback)
	return nil
}

func counterSlotKey(s wsproto.CounterSample) string {
	kind := "delta"
	if s.Cumulative() {
		kind = "cum"
	}
	if s.HopKey != "" {
		return kind + "/k/" + s.HopKey
	}
	return kind + "/p/" + s.Proto + "/" + strconv.Itoa(s.ListenPort)
}

// foldAccounted merges one wire sample into a slot of the same identity.
// Cumulative frames replace the stored total. Delta frames add. A slot that
// already holds a cumulative total ignores a later delta for that identity.
func foldAccounted(slot *accountedSample, s wsproto.CounterSample) {
	if s.Cumulative() {
		slot.cumulative = true
		slot.hopKey = s.HopKey
		if s.CumUp != nil {
			slot.cumUp = *s.CumUp
		}
		if s.CumDown != nil {
			slot.cumDown = *s.CumDown
		}
		slot.sumUp = 0
		slot.sumDown = 0
		slot.lastUp = slot.cumUp
		slot.lastDown = slot.cumDown
		return
	}
	if slot.cumulative {
		return
	}
	up, down := s.BytesUp, s.BytesDown
	if up == 0 && down == 0 && s.BytesDelta > 0 {
		up = s.BytesDelta
	}
	slot.sumUp += up
	slot.sumDown += down
	slot.lastUp = up
	slot.lastDown = down
}

func normalizeAccounted(samples []wsproto.CounterSample) []accountedSample {
	index := map[string]int{}
	var out []accountedSample
	for _, s := range samples {
		key := counterSlotKey(s)
		if i, ok := index[key]; ok {
			foldAccounted(&out[i], s)
			continue
		}
		index[key] = len(out)
		slot := accountedSample{proto: s.Proto, port: s.ListenPort, hopKey: s.HopKey}
		foldAccounted(&slot, s)
		out = append(out, slot)
	}
	return out
}

// applyCounters folds one counters frame into hop, user, and node ledgers.
// Tests and any in-process caller stay synchronous; the websocket reader
// queues through enqueueCounters instead.
func (h *Hub) applyCounters(nodeID int64, samples []wsproto.CounterSample) {
	_ = h.applyBatch(nodeID, normalizeAccounted(samples))
}

// applyCumulative diffs kernel totals into the ledger and also writes that
// same delta through the legacy counters, so the two stay comparable while
// both paths are enabled. The cursor advance happens inside the ledger
// transaction; the legacy write uses the delta observed before that advance.
// A replay of the same totals therefore adds nothing on either path.
func (h *Hub) applyCumulative(nodeID int64, samples []accountedSample) error {
	now := time.Now()
	hour, ts := db.LedgerHour(now)
	in := db.ApplyLedgerInput{NodeID: nodeID, Hour: hour, HourTS: ts, SampleTS: now.Unix(), Cum: true}
	var legacy []accountedSample
	for _, s := range samples {
		in.Samples = append(in.Samples, db.LedgerSample{
			HopKey: s.hopKey, Proto: s.proto, Port: s.port, Up: s.cumUp, Down: s.cumDown,
		})
		if s.hopKey == "" {
			continue
		}
		delta, err := db.PeekCursorSample(h.DB, nodeID, s.hopKey, s.cumUp, s.cumDown)
		if err != nil || (delta.Up == 0 && delta.Down == 0) {
			continue
		}
		legacy = append(legacy, accountedSample{
			proto: s.proto, port: s.port, hopKey: s.hopKey,
			sumUp: delta.Up, sumDown: delta.Down, lastUp: delta.Up, lastDown: delta.Down,
		})
	}
	res, err := db.ApplyLedger(h.DB, in)
	if err != nil {
		return err
	}
	h.notifyQuota(nodeID, res.TouchedUserIDs)
	if res.Discontinuities > 0 {
		log.Printf("hub: node %d counter discontinuity on %d hop(s)", nodeID, res.Discontinuities)
	}
	if res.UnattributedUp > 0 || res.UnattributedDown > 0 {
		log.Printf("hub: node %d unattributed up=%d down=%d", nodeID, res.UnattributedUp, res.UnattributedDown)
	}
	// Peeked deltas keep the speed cache moving. Quota notification already
	// ran from the ledger result above, including a hop whose port no longer
	// matches the live rule.
	if len(legacy) > 0 {
		if db.TrafficLedgerOnly(h.DB) {
			h.accountSamples(nodeID, legacy, false)
		} else {
			h.applyAccounted(nodeID, legacy)
		}
	}
	h.logShadow(nodeID, samples, 0)
	return nil
}

func hopKeysOf(samples []accountedSample) []string {
	seen := map[string]bool{}
	var keys []string
	for _, s := range samples {
		if s.hopKey == "" || seen[s.hopKey] {
			continue
		}
		seen[s.hopKey] = true
		keys = append(keys, s.hopKey)
	}
	return keys
}

// logShadow prints the old column figure beside cycle_billed for users this
// batch could name by hop key. The two are not required to match: node
// one-way billing and rounding still differ. legacy_fallback is its own
// line so it is not treated as part of that gap. A batch with no hop key
// does not invent a comparison.
func (h *Hub) logShadow(nodeID int64, samples []accountedSample, legacyFallback int) {
	keys := hopKeysOf(samples)
	if len(keys) == 0 && legacyFallback == 0 {
		return
	}
	if len(keys) > 0 {
		rows, err := db.ShadowUsersForHops(h.DB, nodeID, keys)
		if err != nil {
			log.Printf("hub: node %d shadow: %v", nodeID, err)
		} else {
			for _, row := range rows {
				log.Printf("hub: node %d shadow user %d legacy=%d cycle_billed=%d", nodeID, row.UserID, row.Legacy, row.CycleBilled)
			}
		}
	}
	log.Printf("hub: node %d shadow legacy_fallback=%d", nodeID, legacyFallback)
}

// applyAccounted bills a batch and writes the legacy columns.
func (h *Hub) applyAccounted(nodeID int64, samples []accountedSample) {
	h.accountSamples(nodeID, samples, true)
}

// accountSamples feeds the speed cache. Quota notification does not run
// here: it follows the ledger commit, which keys hops by hop_key. writeLegacy
// is retained so callers stay source-compatible; the dropped columns are not
// written on either setting.
func (h *Hub) accountSamples(nodeID int64, samples []accountedSample, writeLegacy bool) {
	var rawAdd int64
	for _, s := range samples {
		rawAdd += s.sumUp + s.sumDown
	}

	snap, err := h.loadCounterSnap(nodeID)
	if err != nil {
		log.Printf("hub: node %d counters lookup failed: %v", nodeID, err)
		h.recordSpeed(nodeID, samples, nil, nil)
		return
	}

	type userNode struct{ userID, nodeID int64 }

	ownerSet := map[int64]bool{}
	for _, r := range snap.ruleMap {
		if r != nil && r.OwnerID.Valid {
			ownerSet[r.OwnerID.Int64] = true
		}
	}
	ownerIDs := make([]int64, 0, len(ownerSet))
	for id := range ownerSet {
		ownerIDs = append(ownerIDs, id)
	}
	usersByID := map[int64]*db.User{}
	if len(ownerIDs) > 0 {
		loaded, err := db.GetUsersByIDs(h.DB, ownerIDs)
		if err != nil {
			log.Printf("hub: node %d load users for counters: %v", nodeID, err)
		} else {
			usersByID = loaded
		}
	}

	type hopWrite struct{ lastBytes, lastUp, lastDown, addTotal, addBilled int64 }
	type userLedgerAdd struct{ billed, raw, up, down int64 }
	hopWrites := map[int64]*hopWrite{}
	userNodeAdds := map[userNode]int64{}
	userAdds := map[int64]*userLedgerAdd{}
	ruleExitAdds := map[int64]int64{}
	exitAdds := map[db.UserExitKey]int64{}
	var unmatched int
	var unmatchedPorts []string

	for _, s := range samples {
		totalDelta := s.sumUp + s.sumDown
		// Hop display billing follows the reporting node only. Entry multiplier
		// stays on that figure and is not applied to the user quota.
		nodeBilled := totalDelta
		if snap.unidirectional {
			nodeBilled = s.sumUp
		}
		key := s.proto + "/" + strconv.Itoa(s.port)
		rh, ok := snap.hopMap[key]
		if !ok {
			unmatched++
			if len(unmatchedPorts) < 8 {
				unmatchedPorts = append(unmatchedPorts, key)
			}
			continue
		}
		r := snap.ruleMap[rh.RuleID]
		lastTotal := s.lastUp + s.lastDown

		if r != nil && r.OwnerID.Valid && totalDelta > 0 && len(snap.exitSet) > 0 && rh.Position == snap.maxPos[rh.RuleID] {
			ek := db.UserExitKey{UserID: r.OwnerID.Int64, Host: r.ExitHost, Port: r.ExitPort}
			if snap.exitSet[ek] {
				exitAdds[ek] += totalDelta
			}
		}

		billedBase := nodeBilled
		var userID int64
		hasOwner := r != nil && r.OwnerID.Valid && totalDelta > 0
		if hasOwner {
			userID = r.OwnerID.Int64
			entryMult, ok := snap.multipliers[r.NodeID]
			if !ok || entryMult < 0 {
				entryMult = 1.0
			}
			billedBase = int64(math.Round(float64(nodeBilled) * entryMult))
		}

		w := hopWrites[rh.ID]
		if w == nil {
			w = &hopWrite{}
			hopWrites[rh.ID] = w
		}
		w.lastBytes = lastTotal
		w.lastUp = s.lastUp
		w.lastDown = s.lastDown
		w.addTotal += totalDelta
		if rh.Position == 0 {
			w.addBilled += billedBase
		}
		if !hasOwner {
			continue
		}
		// Grant usage follows the user switch or the reporting node's switch.
		// User quota is charged once, at the last hop, with the same rule.
		oneWay := snap.unidirectional || userIsOneWay(usersByID, userID)
		grantDelta := totalDelta
		if oneWay {
			grantDelta = s.sumUp
		}
		if via, ok := snap.segFirst[rh.RuleID][rh.Position]; ok {
			userNodeAdds[userNode{userID, via}] += grantDelta
		}
		if len(snap.maxPos) > 0 && rh.Position == snap.maxPos[rh.RuleID] && totalDelta > 0 {
			ruleExitAdds[rh.RuleID] += totalDelta
			acc := userAdds[userID]
			if acc == nil {
				acc = &userLedgerAdd{}
				userAdds[userID] = acc
			}
			if oneWay {
				acc.billed += s.sumUp
			} else {
				acc.billed += totalDelta
			}
			acc.raw += totalDelta
			acc.up += s.sumUp
			acc.down += s.sumDown
		}
	}
	if unmatched > 0 {
		log.Printf("hub: node %d counters: %d samples matched no rule_hop (ports %s)", nodeID, unmatched, strings.Join(unmatchedPorts, ","))
	}

	hops := make([]db.RuleHopCounterUpdate, 0, len(hopWrites))
	for id, w := range hopWrites {
		hops = append(hops, db.RuleHopCounterUpdate{
			ID: id, LastBytes: w.lastBytes, LastUp: w.lastUp, LastDown: w.lastDown,
			AddTotal: w.addTotal, AddBilled: w.addBilled,
		})
	}
	grants := make([]db.UserNodeTrafficUpdate, 0, len(userNodeAdds))
	for un, delta := range userNodeAdds {
		grants = append(grants, db.UserNodeTrafficUpdate{UserID: un.userID, NodeID: un.nodeID, Delta: delta})
	}
	users := make([]db.UserTrafficUpdate, 0, len(userAdds))
	for uid, acc := range userAdds {
		if acc == nil || (acc.billed == 0 && acc.up == 0 && acc.down == 0) {
			continue
		}
		users = append(users, db.UserTrafficUpdate{
			UserID: uid, Cycle: acc.billed, Total: acc.billed,
			Up: acc.up, Down: acc.down, Raw: acc.raw,
		})
	}
	exits := make([]db.IDDelta, 0, len(ruleExitAdds))
	for id, delta := range ruleExitAdds {
		exits = append(exits, db.IDDelta{ID: id, Delta: delta})
	}
	ledgers := make([]db.LandingExitTrafficUpdate, 0, len(exitAdds))
	for k, delta := range exitAdds {
		ledgers = append(ledgers, db.LandingExitTrafficUpdate{UserID: k.UserID, Host: k.Host, Port: k.Port, Delta: delta})
	}

	_ = writeLegacy
	_ = rawAdd
	_ = hops
	_ = grants
	_ = users
	_ = exits
	_ = ledgers

	h.recordSpeed(nodeID, samples, snap.hopMap, snap.ruleMap)
}

// notifyQuota runs the quota callback after a ledger commit. It stays off the
// counter loop so a re-push cannot deadlock the reader. userIDs is already
// deduped by ApplyLedger.
func (h *Hub) notifyQuota(nodeID int64, userIDs []int64) {
	if h.OnTrafficUpdate == nil || len(userIDs) == 0 {
		return
	}
	ids := append([]int64(nil), userIDs...)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("hub: OnTrafficUpdate panic: %v", r)
			}
		}()
		for _, uid := range ids {
			h.OnTrafficUpdate(uid, nodeID)
		}
	}()
}

func (h *Hub) flushRawTraffic(nodeID, rawAdd int64) {
}

func (h *Hub) recordSpeed(nodeID int64, samples []accountedSample, hopMap map[string]*db.RuleHop, ruleMap map[int64]*db.Rule) {
	deltas := make([]counterDelta, 0, len(samples))
	for _, s := range samples {
		var ownerID, ruleID int64
		hopPos := -1
		if rh := hopForSpeed(hopMap, s); rh != nil {
			if ruleMap != nil {
				if r := ruleMap[rh.RuleID]; r != nil && r.OwnerID.Valid {
					ownerID = r.OwnerID.Int64
				}
			}
			ruleID = rh.RuleID
			hopPos = rh.Position
		}
		deltas = append(deltas, counterDelta{
			proto:         s.proto,
			listenPortStr: strconv.Itoa(s.port),
			bytesUp:       s.sumUp,
			bytesDown:     s.sumDown,
			ownerID:       ownerID,
			ruleID:        ruleID,
			hopPos:        hopPos,
		})
	}
	h.speedCache.update(nodeID, deltas)
	// Feed the topology page's trailing-5-minute window from entry hops
	// only: every byte of a chain crosses its entry hop exactly once, so
	// position 0 is the chain's own total (never a hop-by-hop sum).
	if h.rateWin != nil {
		now := time.Now()
		for _, d := range deltas {
			if d.ruleID > 0 && d.hopPos == 0 {
				h.rateWin.add(d.ruleID, d.bytesUp+d.bytesDown, now)
			}
		}
	}
}

// hopForSpeed attributes a sample to the rule the dashboard live tile reads.
// hop_key wins: a proto/port miss used to leave rule_id at 0, so the node
// total moved while every rule and the overview tile stayed at 0. The port
// key remains the fallback for an old agent that does not send hop_key.
func hopForSpeed(hopMap map[string]*db.RuleHop, s accountedSample) *db.RuleHop {
	if hopMap == nil {
		return nil
	}
	if s.hopKey != "" {
		for _, rh := range hopMap {
			if rh != nil && rh.HopKey == s.hopKey {
				return rh
			}
		}
	}
	return hopMap[s.proto+"/"+strconv.Itoa(s.port)]
}

func (h *Hub) loadCounterSnap(nodeID int64) (*counterSnap, error) {
	epoch := db.DataEpoch()
	now := time.Now()
	h.counterSnaps.mu.Lock()
	if h.counterSnaps.byNode != nil {
		if s := h.counterSnaps.byNode[nodeID]; s != nil && s.epoch == epoch && now.Sub(s.loaded) < counterSnapTTL {
			h.counterSnaps.mu.Unlock()
			return s, nil
		}
	}
	h.counterSnaps.mu.Unlock()

	snap, err := h.fetchCounterSnap(nodeID)
	if err != nil {
		return nil, err
	}
	snap.epoch = epoch
	snap.loaded = now
	if db.DataEpoch() != epoch {
		return snap, nil
	}
	h.counterSnaps.mu.Lock()
	if h.counterSnaps.byNode == nil {
		h.counterSnaps.byNode = map[int64]*counterSnap{}
	}
	h.counterSnaps.byNode[nodeID] = snap
	h.counterSnaps.mu.Unlock()
	return snap, nil
}

func (h *Hub) fetchCounterSnap(nodeID int64) (*counterSnap, error) {
	hopMap, err := db.RuleHopMapByNode(h.DB, nodeID)
	if err != nil {
		return nil, err
	}
	ruleIDSet := map[int64]bool{}
	for _, rh := range hopMap {
		ruleIDSet[rh.RuleID] = true
	}
	ruleIDs := make([]int64, 0, len(ruleIDSet))
	for id := range ruleIDSet {
		ruleIDs = append(ruleIDs, id)
	}
	ruleMap, err := db.RulesByIDs(h.DB, ruleIDs)
	if err != nil {
		return nil, err
	}
	if ruleMap == nil {
		ruleMap = map[int64]*db.Rule{}
	}
	multipliers, err := db.NodeRateMultipliers(h.DB)
	if err != nil {
		return nil, err
	}
	segFirst, err := db.SegmentFirstHops(h.DB, ruleIDs)
	if err != nil {
		return nil, err
	}
	ownerSet := map[int64]bool{}
	for _, r := range ruleMap {
		if r != nil && r.OwnerID.Valid {
			ownerSet[r.OwnerID.Int64] = true
		}
	}
	ownerIDs := make([]int64, 0, len(ownerSet))
	for id := range ownerSet {
		ownerIDs = append(ownerIDs, id)
	}
	exitSet, err := db.PresentLandingExitSet(h.DB, ownerIDs)
	if err != nil {
		return nil, err
	}
	maxPos, err := db.MaxHopPositions(h.DB, ruleIDs)
	if err != nil {
		return nil, err
	}
	node, err := db.GetNode(h.DB, nodeID)
	if err != nil {
		return nil, err
	}
	return &counterSnap{
		hopMap: hopMap, ruleMap: ruleMap, multipliers: multipliers,
		segFirst: segFirst, exitSet: exitSet, maxPos: maxPos,
		unidirectional: node.Unidirectional,
	}, nil
}

func userIsOneWay(users map[int64]*db.User, id int64) bool {
	u := users[id]
	return u != nil && u.Unidirectional
}

// closeForWritePressure drops the agent connection when the panel cannot
// enqueue another frame. Blocking the reader would stall counter ingest and
// apply acks; dropping the frame would let the agent believe a ruleset landed.
func (ac *agentConn) closeForWritePressure() {
	log.Printf("hub: node %d write queue full, closing connection", ac.nodeID)
	ac.signalClose()
	if ac.ws != nil {
		_ = ac.ws.Close(websocket.StatusTryAgainLater, "write queue full")
	}
}
