package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"nft/internal/db"
	"nft/internal/netguard"
	"nft/internal/nft"
	"nft/internal/resolver"
	"nft/internal/wsproto"
)

const (
	hubWriteTimeout = 10 * time.Second
	// 90s covers a brief stall (slow apply, GC, a delayed pong) without
	// dropping a node that is still forwarding. The agent pings every 10s,
	// so a healthy socket still refreshes well inside this window.
	hubReadTimeout  = 90 * time.Second
	applyAckTimeout = 60 * time.Second
	// hubMaxReadBytes bounds a single WebSocket frame. Counters samples and
	// rule command payloads are small; anything larger is malformed or malicious.
	hubMaxReadBytes = 4 << 20
	// hubWriteTimeoutMax caps size-based write deadlines (see writeTimeoutFor).
	hubWriteTimeoutMax = 5 * time.Minute
)

// writeTimeoutFor scales the per-frame write deadline with payload size so a
// rare large frame (legacy inline upgrade, big apply payload) is not cut off
// by the default 10s budget on slow reverse links.
func writeTimeoutFor(size int) time.Duration {
	const perMB = 3 * time.Second
	d := hubWriteTimeout + time.Duration(size/(1<<20))*perMB
	if d > hubWriteTimeoutMax {
		return hubWriteTimeoutMax
	}
	return d
}

type Hub struct {
	DB *sql.DB

	// OnTrafficUpdate, when set, is invoked once per user whose line, exit, or
	// cycle quota moved in a committed ledger batch. nodeID is the node that
	// reported the batch. The Hub stays a pure transport: it delegates quota
	// policy, and the re-dispatch it may trigger, to the owner that wires this.
	OnTrafficUpdate func(userID int64, nodeID int64)

	// Redispatch re-pushes kernel state to a set of nodes after the hub
	// mutates rule state on their behalf. Keeps the hub transport-only.
	Redispatch func(nodeIDs []int64)

	mu           sync.RWMutex
	conns        map[int64]*agentConn
	speedCache   *speedCache
	rateWin      *ruleRateWindow
	counterSnaps counterSnapCache

	// upgradeMu guards upgradeInFlight, the per-node upgrade
	// single-flight (audit C-3): a node may have only one upgrade in
	// flight across both the synchronous (SendUpgrade) and the
	// fire-and-forget (DispatchUpgrade) paths, so a single upgrade and
	// an upgrade-all can never push competing upgrades to one agent.
	upgradeMu       sync.Mutex
	upgradeInFlight map[int64]bool
}

func NewHub(d *sql.DB) *Hub {
	return &Hub{DB: d, conns: make(map[int64]*agentConn), speedCache: newSpeedCache(), rateWin: newRuleRateWindow(), upgradeInFlight: make(map[int64]bool)}
}

// beginNodeUpgrade claims nodeID's upgrade slot, reporting false when
// an upgrade is already in flight for the node.
func (h *Hub) beginNodeUpgrade(nodeID int64) bool {
	h.upgradeMu.Lock()
	defer h.upgradeMu.Unlock()
	if h.upgradeInFlight == nil {
		h.upgradeInFlight = make(map[int64]bool)
	}
	if h.upgradeInFlight[nodeID] {
		return false
	}
	h.upgradeInFlight[nodeID] = true
	return true
}

func (h *Hub) endNodeUpgrade(nodeID int64) {
	h.upgradeMu.Lock()
	delete(h.upgradeInFlight, nodeID)
	h.upgradeMu.Unlock()
}

type agentConn struct {
	nodeID  int64
	arch    string
	origin  string
	ws      *websocket.Conn
	writeCh chan []byte
	closed  chan struct{}
	// connectIP is the source address of this control connection as the
	// panel sees it (extractIP of the upgrade request). On a NAT box it
	// is the machine's public NAT address — the panel-observed egress.
	connectIP string

	// counterWake is a coalescing signal (buffer 1). The reader merges samples
	// into counterPending and returns; counterLoop does the database work.
	counterWake    chan struct{}
	counterMu      sync.Mutex
	counterPending []accountedSample
	counterIndex   map[string]int
	// counterRetry holds a batch whose ledger write failed (audit E2):
	// it is never folded into newer samples and is re-applied, in
	// order, before any newer batch. counterFlushMu serializes the
	// flusher goroutines (counter worker, reader-sync flush, close
	// path) so batches for one connection apply strictly in order
	// (audit E1).
	counterRetry   []accountedSample
	counterFlushMu sync.Mutex
	// lastSeenUnix is the last TouchNodeLastSeen attempt, in Unix nanoseconds.
	lastSeenUnix atomic.Int64
	// lastResourceWarning is the last watermark written for this session.
	// resourceSeen distinguishes "never written" from "written empty".
	lastResourceWarning atomic.Value
	resourceSeen        atomic.Bool

	// closeOnce guards closed so the multiple close paths (a displaced
	// conn in registerConn, unregisterConn on disconnect, and Hub.Close
	// on shutdown) can race without double-closing the channel.
	closeOnce sync.Once

	pendMu  sync.Mutex
	pending map[string]chan json.RawMessage

	idSeq atomic.Uint64
}

func (a *agentConn) nextID() string {
	return strconv.FormatUint(a.idSeq.Add(1), 36)
}

// signalClose closes ac.closed exactly once, signalling the reader and
// writer loops (and any pending SendApplyRuleset) to stop.
func (a *agentConn) signalClose() {
	a.closeOnce.Do(func() { close(a.closed) })
}

func (h *Hub) IsOnline(nodeID int64) bool {
	h.mu.RLock()
	_, ok := h.conns[nodeID]
	h.mu.RUnlock()
	return ok
}

func (h *Hub) NodeArch(nodeID int64) string {
	h.mu.RLock()
	ac, ok := h.conns[nodeID]
	h.mu.RUnlock()
	if !ok || ac == nil {
		return ""
	}
	return ac.arch
}

// NodeOrigin is scheme://host the agent used to reach this panel (after
// X-Forwarded-*). Empty when the node is offline. Upgrade downloads should
// use this instead of settings.panel_url so a domestic node that connected
// via a CN domain is not sent an overseas IP it cannot pull 8MB from.
func (h *Hub) NodeOrigin(nodeID int64) string {
	h.mu.RLock()
	ac, ok := h.conns[nodeID]
	h.mu.RUnlock()
	if !ok || ac == nil {
		return ""
	}
	return ac.origin
}

// ServeWS handles the /v1/agents WS endpoint. Upgrades the request,
// reads the mandatory hello frame, validates the bearer token against
// nodes.secret, registers the conn, and loops on reads dispatching by
// message type.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // we authenticate via bearer in hello
	})
	if err != nil {
		log.Printf("hub: accept: %v", err)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	helloEnv, err := readEnvelope(ctx, ws, hubReadTimeout)
	if err != nil || helloEnv.Type != wsproto.TypeHello {
		writeError(ctx, ws, "protocol", "expected hello as first frame")
		ws.Close(websocket.StatusPolicyViolation, "no hello")
		return
	}
	var hello wsproto.Hello
	if err := json.Unmarshal(helloEnv.Payload, &hello); err != nil {
		writeError(ctx, ws, "protocol", "malformed hello payload")
		ws.Close(websocket.StatusPolicyViolation, "bad hello")
		return
	}

	node, err := lookupNodeBySecret(h.DB, hello.NodeToken)
	if err != nil || node == nil {
		ack, _ := json.Marshal(wsproto.HelloAck{Error: "unknown or revoked token"})
		writeEnvelope(ctx, ws, wsproto.Envelope{Type: wsproto.TypeHelloAck, ID: helloEnv.ID, Payload: ack})
		ws.Close(websocket.StatusPolicyViolation, "bad token")
		return
	}

	connectIP := extractIP(r)

	// Register before hello_ack so both sides can rely on the invariant
	// "hello_ack visible => conn is in the hub map".
	ac := &agentConn{
		nodeID:      node.ID,
		arch:        hello.Arch,
		origin:      requestOrigin(r),
		ws:          ws,
		writeCh:     make(chan []byte, 16),
		closed:      make(chan struct{}),
		pending:     make(map[string]chan json.RawMessage),
		counterWake: make(chan struct{}, 1),
		connectIP:   connectIP,
	}
	ac.lastSeenUnix.Store(time.Now().UnixNano())
	h.registerConn(ac)
	defer h.unregisterConn(ac)

	poolSize := 4
	if psStr, err := db.GetSetting(h.DB, "pool_size"); err == nil {
		if n, err := strconv.Atoi(psStr); err == nil && n >= 0 {
			poolSize = n
		}
	}
	ackPayload, _ := json.Marshal(wsproto.HelloAck{
		NodeID:            node.ID,
		Name:              node.Name,
		PoolSize:          poolSize,
		PanelLeaseSeconds: panelLeaseHoursFromDB(h.DB) * 3600,
	})
	if err := writeEnvelope(ctx, ws, wsproto.Envelope{Type: wsproto.TypeHelloAck, ID: helloEnv.ID, Payload: ackPayload}); err != nil {
		ws.Close(websocket.StatusInternalError, "ack write failed")
		return
	}

	prevAddress := node.Address
	if err := db.MarkNodeOnline(h.DB, node.ID, hello.AgentVersion, hello.AgentSHA, connectIP); err != nil {
		log.Printf("hub: MarkNodeOnline: %v", err)
	}
	// Old agents omit the disconnect fields. Do not clear a stored reason.
	if hello.LastDisconnectReason != "" {
		if err := db.SetNodeDisconnect(h.DB, node.ID, hello.LastDisconnectReason, hello.LastDisconnectAt); err != nil {
			log.Printf("hub: SetNodeDisconnect: %v", err)
		}
	}
	if hello.UpgradeRolledBack {
		if err := db.MarkNodeUpgradeRolledBack(h.DB, node.ID); err != nil {
			log.Printf("hub: MarkNodeUpgradeRolledBack: %v", err)
		}
	}
	applyDeclaredRelayHosts(h.DB, node, hello.DeclaredRelayHost, hello.DeclaredRelayHostV6)
	fillNodeRelayHosts(h.DB, node, connectIP, hello.ProbedV4, hello.ProbedV6, hello.DeclaredRelayHost, hello.DeclaredRelayHostV6, hello.ControlProxy, hello.ReachableV4)
	// Persist the agent's self-probed outbound IPv4 as the node's probed
	// egress (v0.26.6): on a dual-IP node this — not the relay host — is
	// the address the next hop and any whitelist see. Only a PUBLIC IPv4
	// is stored (v0.26.7): an agent behind NAT probes its default-route
	// local source address — the box's private LAN address (nb.ix
	// reported 172.16.2.29) — which is not an egress identity at all.
	if ip := strings.TrimSpace(hello.ProbedV4); publicIPv4(ip) {
		now := time.Now().Unix()
		if err := db.SetNodeEgressProbed(h.DB, node.ID, ip, now); err != nil {
			log.Printf("hub: SetNodeEgressProbed: %v", err)
		} else {
			node.EgressIPProbed = ip
			node.EgressIPProbedAt = now
		}
	}
	// Record the panel-observed egress (v0.26.7): the source address of
	// this very connection. For a NAT box whose self-probe is private,
	// this is the only truthful public identity the panel has — the NAT
	// address the next hop actually sees. Public IPv4 only; an IPv6 or
	// private (tunneled) control source is not an IPv4 egress.
	if publicIPv4(connectIP) {
		now := time.Now().Unix()
		if err := db.SetNodeEgressObserved(h.DB, node.ID, connectIP, now); err != nil {
			log.Printf("hub: SetNodeEgressObserved: %v", err)
		} else {
			node.EgressIPObserved = connectIP
			node.EgressIPObservedAt = now
		}
	}
	// After fill, so a first seed of an empty relay does not look like a change.
	// node.Address is still the previous connect IP; MarkNodeOnline does not
	// mutate the in-memory struct.
	note := egressChangeNote(prevAddress, connectIP, node.RelayHost, hello.DeclaredRelayHost, node.RelayHostDeclared)
	if note != node.EgressNote {
		if err := db.SetNodeEgressNote(h.DB, node.ID, note); err != nil {
			log.Printf("hub: SetNodeEgressNote: %v", err)
		}
	}
	if hello.PortRange != "" {
		if err := db.ValidatePortRange(hello.PortRange); err == nil {
			_ = db.UpdateNodePortRange(h.DB, node.ID, hello.PortRange)
		}
	}

	// A node may have missed rule changes while it was offline. Reconcile in the
	// background so the hello path is not stuck on the ruleset query. writerLoop
	// is already running, and readerLoop (below) can accept the apply_ack.
	go h.writerLoop(ac)
	go h.counterLoop(ac)
	go h.reconcileOnConnect(node.ID, hello.LastAppliedRev)
	// Bound post-auth frames to the same 4MB the hello path enforces via
	// LimitReader (hubMaxReadBytes); without a read limit one oversized
	// frame from an authenticated agent is buffered whole in memory.
	ac.ws.SetReadLimit(hubMaxReadBytes)
	h.readerLoop(ctx, ac)
}

// reconcileOnConnect re-pushes the node's ruleset after a (re)connect unless the
// agent's reported last-applied rev already matches what the panel would send.
// Redispatch runs off-goroutine, so it schedules the apply without blocking the
// hello path; the apply_ack is handled once readerLoop starts.
func (h *Hub) reconcileOnConnect(nodeID int64, lastAppliedRev string) {
	if h.Redispatch == nil {
		return
	}
	ruleHops, err := db.ActiveRuleHopsForPush(h.DB, nodeID)
	if err != nil {
		// Can't compute the target rev — force a resync rather than risk drift.
		go h.Redispatch([]int64{nodeID})
		return
	}
	rules, err := buildRulesChecked(h.DB, ruleHops)
	if err != nil {
		// Can't compute the target rev — force a resync rather than risk drift.
		go h.Redispatch([]int64{nodeID})
		return
	}
	if lastAppliedRev != "" && computeRev(rules) == lastAppliedRev {
		return
	}
	go h.Redispatch([]int64{nodeID})
}

func (h *Hub) registerConn(ac *agentConn) {
	h.mu.Lock()
	if old, ok := h.conns[ac.nodeID]; ok {
		old.signalClose()
		old.ws.Close(websocket.StatusGoingAway, "replaced by newer connection")
	}
	h.conns[ac.nodeID] = ac
	h.mu.Unlock()
}

func (h *Hub) unregisterConn(ac *agentConn) {
	h.mu.Lock()
	// Only the connection still registered for the node may stamp it
	// offline (audit C-S3): when a reconnect displaces this connection,
	// the newer one is live, and stamping offline here produced a bogus
	// offline window of about one ping cycle.
	current := false
	if cur, ok := h.conns[ac.nodeID]; ok && cur == ac {
		delete(h.conns, ac.nodeID)
		current = true
	}
	h.mu.Unlock()
	ac.signalClose()
	if current {
		_ = db.MarkNodeOffline(h.DB, ac.nodeID)
	}
}

// DisconnectNode drops the node's live agent connection, if any. Used
// when its credential is reset (audit C6): the old secret must stop
// working immediately, not whenever the connection happens to drop.
func (h *Hub) DisconnectNode(nodeID int64) {
	h.mu.Lock()
	ac, ok := h.conns[nodeID]
	if ok {
		delete(h.conns, nodeID)
	}
	h.mu.Unlock()
	if !ok {
		return
	}
	ac.signalClose()
	_ = ac.ws.Close(websocket.StatusGoingAway, "token reset")
}

// Close gracefully shuts down every agent connection.
func (h *Hub) Close() {
	h.mu.Lock()
	conns := make([]*agentConn, 0, len(h.conns))
	for _, ac := range h.conns {
		conns = append(conns, ac)
	}
	h.conns = make(map[int64]*agentConn)
	h.mu.Unlock()

	for _, ac := range conns {
		ac.signalClose()
		_ = ac.ws.Close(websocket.StatusGoingAway, "panel shutting down")
	}
}

func (h *Hub) writerLoop(ac *agentConn) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("hub: writerLoop panic for node %d: %v", ac.nodeID, r)
			ac.signalClose()
		}
	}()
	for {
		select {
		case <-ac.closed:
			return
		case b := <-ac.writeCh:
			ctx, cancel := context.WithTimeout(context.Background(), writeTimeoutFor(len(b)))
			err := ac.ws.Write(ctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				ac.ws.Close(websocket.StatusInternalError, "write error")
				return
			}
		}
	}
}

func (h *Hub) readerLoop(parent context.Context, ac *agentConn) {
	defer func() {
		// The counter worker can observe close and exit before this loop
		// finishes the frame it already read. Flush here so that batch is
		// still recorded.
		h.flushPendingCounters(ac)
		if r := recover(); r != nil {
			log.Printf("hub: readerLoop panic for node %d: %v", ac.nodeID, r)
			ac.signalClose()
		}
	}()
	for {
		ctx, cancel := context.WithTimeout(parent, hubReadTimeout)
		_, b, err := ac.ws.Read(ctx)
		cancel()
		if err != nil {
			return
		}
		var env wsproto.Envelope
		if err := json.Unmarshal(b, &env); err != nil {
			log.Printf("hub: malformed envelope from node %d: %v", ac.nodeID, err)
			continue
		}
		switch env.Type {
		case wsproto.TypePing:
			pong, _ := json.Marshal(wsproto.Pong{TS: time.Now().UnixMilli()})
			ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypePong, ID: env.ID, Payload: pong})
			// Heartbeat writes are throttled. Agents ping ~10s; one UPDATE
			// every 20s still lands inside the 45s stale-online window.
			ac.maybeTouchLastSeen(h.DB)
			h.noteResourceWarning(ac, env.Payload)
		case wsproto.TypeCounters:
			var co wsproto.Counters
			if err := json.Unmarshal(env.Payload, &co); err != nil {
				log.Printf("hub: node %d malformed counters: %v", ac.nodeID, err)
				continue
			}
			ac.enqueueCounters(co.Samples)
			// Settle synchronously, in frame order (audit E1): the
			// agent sends pre/post-flush epochs as separate frames,
			// and the ledger cursor only advances correctly if each
			// frame's totals are applied before the next frame folds
			// in. A failure keeps the batch in the retry slot; the
			// counter worker retries it (audit E2).
			_ = h.flushPendingCounters(ac)
		case wsproto.TypeRuleCreate:
			h.handleRuleCreate(ac, env)
		case wsproto.TypeRuleUpdate:
			h.handleRuleUpdate(ac, env)
		case wsproto.TypeMigrateRules:
			h.handleMigrateRules(ac, env)
		case wsproto.TypeRuleHopEdit:
			var e wsproto.RuleHopEdit
			if err := json.Unmarshal(env.Payload, &e); err != nil {
				sendRuleAckErr(ac, env.ID, "malformed payload")
				continue
			}
			entry, cerr := h.applyRuleHopEdit(ac.nodeID, e.RuleID, e.ListenPort, e.Mode, e.Comment)
			ack := wsproto.RuleCmdAck{OK: cerr == nil, Entry: entry}
			if cerr != nil {
				ack.Error = cerr.Error()
			}
			ackP, _ := json.Marshal(ack)
			ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeRuleCmdAck, ID: env.ID, Payload: ackP})
		case wsproto.TypeRuleDelete:
			var dl wsproto.RuleDelete
			if err := json.Unmarshal(env.Payload, &dl); err != nil {
				sendRuleAckErr(ac, env.ID, "malformed payload")
				continue
			}
			cerr := h.applyRuleDelete(ac.nodeID, dl.RuleID)
			ack := wsproto.RuleCmdAck{OK: cerr == nil}
			if cerr != nil {
				ack.Error = cerr.Error()
			}
			ackP, _ := json.Marshal(ack)
			ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeRuleCmdAck, ID: env.ID, Payload: ackP})
		case wsproto.TypeApplyAck, wsproto.TypeHelloAck, wsproto.TypeUpgradeAck, wsproto.TypeProbeAck, wsproto.TypeLogs, wsproto.TypeCounterSnapshotAck:
			ac.dispatchAck(env)
		default:
			log.Printf("hub: node %d unknown frame type %q", ac.nodeID, env.Type)
		}
	}
}

func (ac *agentConn) enqueueWrite(env wsproto.Envelope) {
	b, err := json.Marshal(env)
	if err != nil {
		return
	}
	select {
	case ac.writeCh <- b:
	case <-ac.closed:
	default:
		ac.closeForWritePressure()
	}
}

func (ac *agentConn) dispatchAck(env wsproto.Envelope) {
	ac.pendMu.Lock()
	ch, ok := ac.pending[env.ID]
	if ok {
		delete(ac.pending, env.ID)
	}
	ac.pendMu.Unlock()
	if ok {
		ch <- env.Payload
	}
}

func (h *Hub) SendApplyRuleset(nodeID int64, rules []nft.Rule, rev string) (string, error) {
	h.mu.RLock()
	ac, ok := h.conns[nodeID]
	h.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("node %d not connected", nodeID)
	}
	id := ac.nextID()
	ch := make(chan json.RawMessage, 1)
	ac.pendMu.Lock()
	ac.pending[id] = ch
	ac.pendMu.Unlock()
	defer func() {
		ac.pendMu.Lock()
		delete(ac.pending, id)
		ac.pendMu.Unlock()
	}()

	payload, _ := json.Marshal(wsproto.ApplyRuleset{Rev: rev, Rules: rules})
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeApplyRuleset, ID: id, Payload: payload})

	select {
	case raw := <-ch:
		var ack wsproto.ApplyAck
		if err := json.Unmarshal(raw, &ack); err != nil {
			return "", fmt.Errorf("malformed apply_ack: %w", err)
		}
		if !ack.OK {
			return "", fmt.Errorf("apply rejected: %s", ack.Error)
		}
		return ack.Warning, nil
	case <-time.After(applyAckTimeout):
		return "", errors.New("apply_ack timeout")
	case <-ac.closed:
		return "", errors.New("connection closed before ack")
	}
}

// noteResourceWarning writes the watermark only when the ping JSON contains
// the key. Apply keepalive pings and old agents omit it and must not clear
// a warning the periodic ping already stored.
func (h *Hub) noteResourceWarning(ac *agentConn, payload json.RawMessage) {
	if len(payload) == 0 {
		return
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(payload, &raw) != nil {
		return
	}
	rw, ok := raw["resource_warning"]
	if !ok {
		return
	}
	var warning string
	if json.Unmarshal(rw, &warning) != nil {
		return
	}
	prev, _ := ac.lastResourceWarning.Load().(string)
	if ac.resourceSeen.Load() && prev == warning {
		return
	}
	ac.lastResourceWarning.Store(warning)
	ac.resourceSeen.Store(true)
	if err := db.SetNodeResourceWarning(h.DB, ac.nodeID, warning); err != nil {
		log.Printf("hub: resource warning: %v", err)
	}
}

func (h *Hub) SendProbe(nodeID int64, target string) (wsproto.ProbeAck, error) {
	return h.SendProbeMode(nodeID, target, "")
}

// SendProbeTimeout is SendProbe with a caller-chosen wait bound (<= 0
// keeps the default 10s). Used on latency-sensitive paths such as the
// auto-switch fast chain probe, where the generic 10s timeout would
// stall the caller.
func (h *Hub) SendProbeTimeout(nodeID int64, target string, timeout time.Duration) (wsproto.ProbeAck, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return h.sendProbe(nodeID, target, "", timeout)
}

func (h *Hub) SendProbeMode(nodeID int64, target, mode string) (wsproto.ProbeAck, error) {
	return h.sendProbe(nodeID, target, mode, 10*time.Second)
}

func (h *Hub) sendProbe(nodeID int64, target, mode string, timeout time.Duration) (wsproto.ProbeAck, error) {
	h.mu.RLock()
	ac, ok := h.conns[nodeID]
	h.mu.RUnlock()
	if !ok {
		return wsproto.ProbeAck{}, fmt.Errorf("node %d not connected", nodeID)
	}
	id := ac.nextID()
	ch := make(chan json.RawMessage, 1)
	ac.pendMu.Lock()
	ac.pending[id] = ch
	ac.pendMu.Unlock()
	defer func() {
		ac.pendMu.Lock()
		delete(ac.pending, id)
		ac.pendMu.Unlock()
	}()

	payload, _ := json.Marshal(wsproto.Probe{Target: target, Mode: mode})
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeProbe, ID: id, Payload: payload})

	select {
	case raw := <-ch:
		var ack wsproto.ProbeAck
		if err := json.Unmarshal(raw, &ack); err != nil {
			return wsproto.ProbeAck{}, fmt.Errorf("malformed probe_ack: %w", err)
		}
		return ack, nil
	case <-time.After(timeout):
		return wsproto.ProbeAck{}, errors.New("probe timeout")
	case <-ac.closed:
		return wsproto.ProbeAck{}, errors.New("connection closed")
	}
}

// PullCounterSnapshot asks the connected agent for kernel totals and hop
// keys. It does not change counter_cursor. The request is its own frame,
// not a probe and not a log pull.
func (h *Hub) PullCounterSnapshot(nodeID int64) (wsproto.CounterSnapshot, error) {
	h.mu.RLock()
	ac, ok := h.conns[nodeID]
	h.mu.RUnlock()
	if !ok {
		return wsproto.CounterSnapshot{}, fmt.Errorf("节点未连接")
	}
	id := ac.nextID()
	ch := make(chan json.RawMessage, 1)
	ac.pendMu.Lock()
	ac.pending[id] = ch
	ac.pendMu.Unlock()
	defer func() {
		ac.pendMu.Lock()
		delete(ac.pending, id)
		ac.pendMu.Unlock()
	}()
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeCounterSnapshot, ID: id})
	select {
	case raw := <-ch:
		var snap wsproto.CounterSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			return wsproto.CounterSnapshot{}, fmt.Errorf("malformed counter snapshot: %w", err)
		}
		if snap.Error != "" {
			return wsproto.CounterSnapshot{}, errors.New(snap.Error)
		}
		if snap.Samples == nil {
			snap.Samples = []wsproto.CounterSample{}
		}
		return snap, nil
	case <-time.After(10 * time.Second):
		return wsproto.CounterSnapshot{}, errors.New("拉取计数器超时")
	case <-ac.closed:
		return wsproto.CounterSnapshot{}, errors.New("节点未连接")
	}
}

// PullLogs asks the connected agent for its recent filtered log ring.
func (h *Hub) PullLogs(nodeID int64) ([]string, error) {
	h.mu.RLock()
	ac, ok := h.conns[nodeID]
	h.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("节点未连接")
	}
	id := ac.nextID()
	ch := make(chan json.RawMessage, 1)
	ac.pendMu.Lock()
	ac.pending[id] = ch
	ac.pendMu.Unlock()
	defer func() {
		ac.pendMu.Lock()
		delete(ac.pending, id)
		ac.pendMu.Unlock()
	}()

	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypePullLogs, ID: id})
	select {
	case raw := <-ch:
		var logs wsproto.Logs
		if err := json.Unmarshal(raw, &logs); err != nil {
			return nil, fmt.Errorf("malformed logs: %w", err)
		}
		if logs.Lines == nil {
			logs.Lines = []string{}
		}
		return logs.Lines, nil
	case <-time.After(10 * time.Second):
		return nil, errors.New("拉取日志超时")
	case <-ac.closed:
		return nil, errors.New("节点未连接")
	}
}

func (h *Hub) BroadcastConfigUpdate(poolSize, leaseSeconds int) {
	payload, _ := json.Marshal(wsproto.ConfigUpdate{PoolSize: poolSize, PanelLeaseSeconds: leaseSeconds})
	env := wsproto.Envelope{Type: wsproto.TypeConfigUpdate, Payload: payload}
	h.mu.RLock()
	conns := make([]*agentConn, 0, len(h.conns))
	for _, ac := range h.conns {
		conns = append(conns, ac)
	}
	h.mu.RUnlock()
	for _, ac := range conns {
		ac.enqueueWrite(env)
	}
}

// Helpers --------------------------------------------------------------

// trustedProxyNets contains the CIDRs from which X-Forwarded-For / X-Real-IP
// are considered trustworthy. Defaults to loopback and RFC1918 private ranges
// so a same-machine or LAN reverse proxy is trusted, but a random internet peer
// cannot spoof its address. The server also calls this for the speed/landing
// HTTP endpoints, so it lives on Hub's helper section rather than inside the
// WS handler.
var trustedProxyNets = func() []*net.IPNet {
	nets := []*net.IPNet{}
	for _, cidr := range []string{"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}()

func isTrustedProxy(ip net.IP) bool {
	for _, n := range trustedProxyNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func extractIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.Trim(host, "[]")
	remoteIP := net.ParseIP(host)
	if remoteIP != nil && isTrustedProxy(remoteIP) {
		if ip := forwardedClientIP(r); ip != "" {
			return ip
		}
	}
	if i := strings.LastIndex(host, ":"); i > 0 && remoteIP == nil {
		host = host[:i]
	}
	return host
}

// forwardedClientIP returns the client address added by a trusted proxy.
// The leftmost X-Forwarded-For entry is chosen by the client, so a spoofed
// prefix must not win. Walk from the right and skip other trusted proxies.
func forwardedClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(parts[i]))
			if ip == nil || isTrustedProxy(ip) {
				continue
			}
			return ip.String()
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		if ip := net.ParseIP(xri); ip != nil && !isTrustedProxy(ip) {
			return ip.String()
		}
	}
	return ""
}

// fillNodeRelayHosts seeds relay_host/relay_host_v6 for a node that hasn't
// had them set yet. connectIP (the address the panel observed this WS
// connection arrive from) is authoritative for whichever family it belongs
// to — it reflects the address as seen after any NAT, unlike a locally
// self-probed address. The agent's self-probed address only fills the
// OTHER family, the one this connection didn't use. Never overwrites a
// manually-configured value (only fires when the DB field is still empty).
//
// Exception: when controlProxy is set, this websocket arrived through that
// proxy, so connectIP is the proxy, not the node. It must not be written
// into relay_host. A previous seed that still equals the proxy (or this
// connection's source) is replaced with reachableV4, or cleared, unless the
// operator declared the field. A saved address that is neither the proxy
// nor this connection's source is left alone.
//
// relay_host must always hold a v4 literal or hostname: an IPv6 literal
// found there can only be leftover data from before the two fields were
// split by address family. Such a value is evicted from relay_host
// unconditionally, so the empty-field seeding below can re-fill it with a
// proper v4 value. It is migrated into relay_host_v6 only when this
// connection didn't itself supply a fresher v6 connectIP: connectIP is
// always more authoritative than data carried over from before the split,
// since the agent's address may well have changed since that data was
// written. This makes stale data self-heal on the node's next connection
// instead of persisting forever, without letting the stale value block a
// fresher one from landing.
//
// declaredV4/declaredV6 come from this same hello's applyDeclaredRelayHosts
// call. A non-empty declared value — even one that failed validation and so
// was never written — means the operator expressed intent for that family;
// auto-filling it from connectIP would silently paper over a rejected
// declaration with the very kind of address (the connection's outbound
// route) the declare feature exists to override. So a non-empty declared
// value suppresses auto-fill for its family regardless of whether it was
// valid. Nodes that never declare anything see declaredV4/declaredV6 always
// empty, so this guard is always true for them and behavior is unchanged.
func fillNodeRelayHosts(d *sql.DB, node *db.Node, connectIP, probedV4, probedV6, declaredV4, declaredV6, controlProxy, reachableV4 string) {
	connectIsV6 := false
	if ip := net.ParseIP(connectIP); ip != nil {
		connectIsV6 = ip.To4() == nil
	}
	proxyHost := controlProxyHost(controlProxy)
	proxied := proxyHost != ""
	if ip := net.ParseIP(node.RelayHost); ip != nil && ip.To4() == nil {
		if node.RelayHostV6 == "" && !(connectIsV6 && connectIP != "") {
			_ = db.UpdateNodeRelayHostV6(d, node.ID, node.RelayHost)
			node.RelayHostV6 = node.RelayHost
		}
		_ = db.UpdateNodeRelayHost(d, node.ID, "")
		node.RelayHost = ""
	}
	candidate := relayCandidate(reachableV4, proxyHost, connectIP)
	writeV4 := func(host string) {
		if node.RelayHost == host {
			return
		}
		if err := db.UpdateNodeRelayHost(d, node.ID, host); err != nil {
			log.Printf("hub: node %d relay_host: %v", node.ID, err)
			return
		}
		node.RelayHost = host
	}
	if node.RelayHost == "" && declaredV4 == "" {
		if !proxied && !connectIsV6 && connectIP != "" {
			writeV4(connectIP)
		} else if candidate != "" {
			writeV4(candidate)
		} else if !connectIsV6 && probedV4 != "" && !proxied {
			writeV4(probedV4)
		}
	} else if proxied && declaredV4 == "" && !node.RelayHostDeclared && relayHostIsControlPath(node.RelayHost, proxyHost, connectIP) {
		if candidate != "" {
			log.Printf("hub: node %d relay_host %q is the control proxy, using %s", node.ID, node.RelayHost, candidate)
			writeV4(candidate)
		} else {
			log.Printf("hub: node %d relay_host %q is the control proxy, clearing", node.ID, node.RelayHost)
			writeV4("")
		}
	}
	if node.RelayHostV6 == "" && declaredV6 == "" {
		if connectIsV6 && connectIP != "" && !proxied {
			_ = db.UpdateNodeRelayHostV6(d, node.ID, connectIP)
		} else if probedV6 != "" {
			_ = db.UpdateNodeRelayHostV6(d, node.ID, probedV6)
		}
	}
}

func controlProxyHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.Trim(u.Hostname(), "[]")
}

func sameHost(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	ia, ib := net.ParseIP(a), net.ParseIP(b)
	if ia != nil && ib != nil {
		return ia.Equal(ib)
	}
	return strings.EqualFold(a, b)
}

func publicRelayIPv4(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	if v4.IsPrivate() || v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsMulticast() || v4.IsUnspecified() {
		return false
	}
	if v4[0] == 100 && v4[1]&0xc0 == 64 {
		return false
	}
	if v4[0] == 0 || v4[0] >= 224 {
		return false
	}
	return true
}

func relayCandidate(reachable, proxyHost, connectIP string) string {
	ip := strings.TrimSpace(reachable)
	if !publicRelayIPv4(ip) {
		return ""
	}
	if sameHost(ip, proxyHost) || sameHost(ip, connectIP) {
		return ""
	}
	return ip
}

func relayHostIsControlPath(relay, proxyHost, connectIP string) bool {
	if relay == "" {
		return false
	}
	if proxyHost != "" && sameHost(relay, proxyHost) {
		return true
	}
	return connectIP != "" && sameHost(relay, connectIP)
}

// applyDeclaredRelayHosts handles operator-declared relay_host/relay_host_v6
// values sent via Hello.DeclaredRelayHost/DeclaredRelayHostV6 (see
// cmd/nft-agent's --relay-host/--relay-host-v6 flags). Unlike
// fillNodeRelayHosts, which only ever seeds an empty field once, a declared
// value is authoritative: it overwrites whatever is in the DB on every
// hello where it's present, so config drift self-heals. When the daemon
// stops declaring a value (flag removed, daemon restarted), the DB field
// unlocks but keeps its last value rather than going blank, so a live route
// doesn't disappear out from under the running link.
func applyDeclaredRelayHosts(d *sql.DB, node *db.Node, declaredV4, declaredV6 string) {
	if declaredV4 != "" {
		if isValidRelayHost(declaredV4) {
			if node.RelayHost != declaredV4 || !node.RelayHostDeclared {
				_ = db.UpdateNodeRelayHost(d, node.ID, declaredV4)
				_ = db.SetNodeRelayHostDeclared(d, node.ID, true)
				node.RelayHost, node.RelayHostDeclared = declaredV4, true
			}
		} else {
			log.Printf("hub: node %d declared invalid relay_host %q, ignoring", node.ID, declaredV4)
		}
	} else if node.RelayHostDeclared {
		_ = db.SetNodeRelayHostDeclared(d, node.ID, false)
		node.RelayHostDeclared = false
	}

	if declaredV6 != "" {
		if isValidRelayHostV6(declaredV6) {
			if node.RelayHostV6 != declaredV6 || !node.RelayHostV6Declared {
				_ = db.UpdateNodeRelayHostV6(d, node.ID, declaredV6)
				_ = db.SetNodeRelayHostV6Declared(d, node.ID, true)
				node.RelayHostV6, node.RelayHostV6Declared = declaredV6, true
			}
		} else {
			log.Printf("hub: node %d declared invalid relay_host_v6 %q, ignoring", node.ID, declaredV6)
		}
	} else if node.RelayHostV6Declared {
		_ = db.SetNodeRelayHostV6Declared(d, node.ID, false)
		node.RelayHostV6Declared = false
	}
}

func lookupNodeBySecret(d *sql.DB, secret string) (*db.Node, error) {
	if secret == "" {
		return nil, errors.New("empty secret")
	}
	// Node secrets are stored as SHA-256 hashes (audit B1); the agent
	// presents the plaintext value, so hash it and compare hashes. The
	// UNIQUE index on nodes.secret (audit C5) guarantees the match is
	// at most one node.
	var id int64
	err := d.QueryRow(`SELECT id FROM nodes WHERE secret=? AND disabled=0`, db.HashToken(secret)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return db.GetNode(d, id)
}

func readEnvelope(ctx context.Context, ws *websocket.Conn, timeout time.Duration) (wsproto.Envelope, error) {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, r, err := ws.Reader(rctx)
	if err != nil {
		return wsproto.Envelope{}, err
	}
	b, err := io.ReadAll(io.LimitReader(r, hubMaxReadBytes+1))
	if err != nil {
		return wsproto.Envelope{}, err
	}
	if len(b) > hubMaxReadBytes {
		return wsproto.Envelope{}, fmt.Errorf("frame exceeds %d bytes", hubMaxReadBytes)
	}
	var env wsproto.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return wsproto.Envelope{}, err
	}
	return env, nil
}

func writeEnvelope(ctx context.Context, ws *websocket.Conn, env wsproto.Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, writeTimeoutFor(len(b)))
	defer cancel()
	return ws.Write(wctx, websocket.MessageText, b)
}

func writeError(ctx context.Context, ws *websocket.Conn, code, msg string) {
	p, _ := json.Marshal(wsproto.Error{Code: code, Message: msg})
	_ = writeEnvelope(ctx, ws, wsproto.Envelope{Type: wsproto.TypeError, Payload: p})
}

// applyRuleHopEdit folds a node-reported edit to its hop in ruleID back
// into the rule skeleton and re-dispatches every node the regeneration
// touched, returning the rule's copyable entry endpoint. The hop is located
// by (ruleID, nodeID): a rule can't repeat a node, so that pair is unique.
func (h *Hub) applyRuleHopEdit(nodeID, ruleID int64, listenPort int, mode, comment string) (string, error) {
	r, err := db.GetRule(h.DB, ruleID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("规则不存在")
	}
	if err != nil {
		return "", err
	}
	hops, err := db.ListRuleHops(h.DB, ruleID)
	if err != nil {
		return "", err
	}
	found := false
	inputs := make([]db.HopInput, len(hops))
	for i, hp := range hops {
		in := db.HopInput{NodeID: hp.NodeID, Mode: hp.Mode, ViaNodeID: hp.ViaNodeID}
		if hp.NodeID == nodeID {
			found = true
			in.DesiredPort = listenPort
			in.Mode = db.NormalizeForwardMode(mode)
			in.Comment = comment
		}
		inputs[i] = in
	}
	if !found {
		return "", fmt.Errorf("节点不在该规则上")
	}
	tx, err := h.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	entry, _, affected, err := db.RegenerateRule(tx, r, inputs, nil)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if h.Redispatch != nil {
		h.Redispatch(affected)
	}
	return entry, nil
}

// applyRuleDelete removes the whole rule (all hops on all nodes) on behalf
// of a node that participates in it, then re-dispatches every node that ran
// its hops so the deleted rules leave the kernel.
func (h *Hub) applyRuleDelete(nodeID, ruleID int64) error {
	hops, err := db.ListRuleHops(h.DB, ruleID)
	if err != nil {
		return err
	}
	onRule := false
	for _, hp := range hops {
		if hp.NodeID == nodeID {
			onRule = true
			break
		}
	}
	if !onRule {
		return fmt.Errorf("节点不在该规则上")
	}
	nodes, err := db.DeleteRule(h.DB, ruleID)
	if err != nil {
		return err
	}
	if h.Redispatch != nil {
		h.Redispatch(nodes)
	}
	return nil
}

// handleRuleCreate creates a new single-hop rule on the requesting node.
// The node must have an owner (via node.owner_id) who is active and within quota.
// validateWSRuleExit applies the HTTP save path's exit checks to the
// agent WS rule channel (audit A4): host syntax, port range, and the
// netguard destination policy at the rule owner's tier. Before this,
// the WS handlers wrote req.ExitHost/ExitPort straight into db.Rule,
// bypassing every check the HTTP path enforces; the materialization
// guard (batch 1) caught blocked destinations one step later, but
// malformed hosts/ports were stored as-is.
func validateWSRuleExit(host string, port int, ownerRole string) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("出口端口非法")
	}
	if host == "" {
		return fmt.Errorf("出口地址不能为空")
	}
	if net.ParseIP(host) == nil && !resolver.PlausibleHostname(host) {
		return fmt.Errorf("出口地址非法：%q 不是合法 IP 或域名", host)
	}
	return validateExitTarget(host, netguard.TierForRole(ownerRole))
}

func (h *Hub) handleRuleCreate(ac *agentConn, env wsproto.Envelope) {
	var req wsproto.RuleCreate
	if err := json.Unmarshal(env.Payload, &req); err != nil {
		sendRuleAckErr(ac, env.ID, "malformed payload")
		return
	}
	node, err := db.GetNode(h.DB, ac.nodeID)
	if err != nil {
		sendRuleAckErr(ac, env.ID, "节点不存在")
		return
	}
	if node.OwnerID == nil {
		sendRuleAckErr(ac, env.ID, "节点无归属用户")
		return
	}
	ownerID := *node.OwnerID
	u, err := db.GetUserByID(h.DB, ownerID)
	if err != nil {
		sendRuleAckErr(ac, env.ID, "归属用户不存在")
		return
	}
	if u.Disabled {
		sendRuleAckErr(ac, env.ID, "用户已被禁用")
		return
	}
	if u.ExpiresAt.Valid && u.ExpiresAt.Int64 > 0 && u.ExpiresAt.Int64 < time.Now().Unix() {
		sendRuleAckErr(ac, env.ID, "用户已过期")
		return
	}
	if err := validateWSRuleExit(req.ExitHost, req.ExitPort, u.Role); err != nil {
		sendRuleAckErr(ac, env.ID, err.Error())
		return
	}
	// Quota count + insert in one BEGIN IMMEDIATE transaction (audit C1).
	rl := &db.Rule{
		NodeID:   ac.nodeID,
		OwnerID:  sql.NullInt64{Int64: ownerID, Valid: true},
		Name:     req.Name,
		Proto:    req.Proto,
		ExitHost: req.ExitHost,
		ExitPort: req.ExitPort,
		Comment:  req.Comment,
	}
	hop := db.HopInput{NodeID: ac.nodeID, Mode: db.NormalizeForwardMode(req.Mode), ViaNodeID: ac.nodeID}
	if req.ListenPort > 0 {
		hop.DesiredPort = req.ListenPort
	}
	var entry string
	var affected []int64
	txErr := db.RunImmediateTx(context.Background(), h.DB, func(tx db.DBTX) error {
		total, _ := db.CountRulesForUser(tx, ownerID)
		if total >= u.MaxForwards {
			return &quotaError{msg: fmt.Sprintf("超出用户最大转发数（%d）", u.MaxForwards)}
		}
		id, err := db.CreateRule(tx, rl)
		if err != nil {
			return err
		}
		rl.ID = id
		var e string
		e, _, affected, err = db.RegenerateRule(tx, rl, []db.HopInput{hop}, nil)
		if err != nil {
			return err
		}
		entry = e
		return nil
	})
	if txErr != nil {
		sendRuleAckErr(ac, env.ID, txErr.Error())
		return
	}
	if h.Redispatch != nil {
		go h.Redispatch(affected)
	}
	ackP, _ := json.Marshal(wsproto.RuleCmdAck{OK: true, Entry: entry})
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeRuleCmdAck, ID: env.ID, Payload: ackP})
}

// handleRuleUpdate modifies a single-hop rule's header and regenerates it.
// Only rules with exactly 1 hop that belong to the node's owner are editable.
func (h *Hub) handleRuleUpdate(ac *agentConn, env wsproto.Envelope) {
	var req wsproto.RuleUpdate
	if err := json.Unmarshal(env.Payload, &req); err != nil {
		sendRuleAckErr(ac, env.ID, "malformed payload")
		return
	}
	node, err := db.GetNode(h.DB, ac.nodeID)
	if err != nil {
		sendRuleAckErr(ac, env.ID, "节点不存在")
		return
	}
	if node.OwnerID == nil {
		sendRuleAckErr(ac, env.ID, "节点无归属用户")
		return
	}
	rl, err := db.GetRule(h.DB, req.RuleID)
	if err != nil {
		sendRuleAckErr(ac, env.ID, "规则不存在")
		return
	}
	if !rl.OwnerID.Valid || rl.OwnerID.Int64 != *node.OwnerID {
		sendRuleAckErr(ac, env.ID, "无权操作该规则")
		return
	}
	// Only single-hop rules are editable from a node
	hops, err := db.ListRuleHops(h.DB, req.RuleID)
	if err != nil {
		sendRuleAckErr(ac, env.ID, "读取跳数失败")
		return
	}
	if len(hops) != 1 {
		sendRuleAckErr(ac, env.ID, "仅支持编辑单跳规则")
		return
	}

	if ou, oerr := db.GetUserByID(h.DB, *node.OwnerID); oerr == nil {
		if err := validateWSRuleExit(req.ExitHost, req.ExitPort, ou.Role); err != nil {
			sendRuleAckErr(ac, env.ID, err.Error())
			return
		}
	}
	rl.Name = req.Name
	rl.Proto = req.Proto
	rl.ExitHost = req.ExitHost
	rl.ExitPort = req.ExitPort
	rl.Comment = req.Comment

	tx, err := h.DB.Begin()
	if err != nil {
		sendRuleAckErr(ac, env.ID, "内部错误")
		return
	}
	defer tx.Rollback()

	if err := db.UpdateRuleHeader(tx, rl); err != nil {
		sendRuleAckErr(ac, env.ID, err.Error())
		return
	}
	hop := db.HopInput{NodeID: ac.nodeID, Mode: db.NormalizeForwardMode(req.Mode), ViaNodeID: ac.nodeID}
	if req.ListenPort > 0 {
		hop.DesiredPort = req.ListenPort
	}
	entry, _, affected, err := db.RegenerateRule(tx, rl, []db.HopInput{hop}, nil)
	if err != nil {
		sendRuleAckErr(ac, env.ID, err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		sendRuleAckErr(ac, env.ID, "提交失败")
		return
	}
	if h.Redispatch != nil {
		go h.Redispatch(affected)
	}
	ackP, _ := json.Marshal(wsproto.RuleCmdAck{OK: true, Entry: entry})
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeRuleCmdAck, ID: env.ID, Payload: ackP})
}

// handleMigrateRules bulk-imports rules from an agent's local state.
// Each rule becomes a new single-hop rule owned by the node's owner.
func (h *Hub) handleMigrateRules(ac *agentConn, env wsproto.Envelope) {
	var req wsproto.MigrateRules
	if err := json.Unmarshal(env.Payload, &req); err != nil {
		sendRuleAckErr(ac, env.ID, "malformed payload")
		return
	}
	node, err := db.GetNode(h.DB, ac.nodeID)
	if err != nil {
		sendRuleAckErr(ac, env.ID, "节点不存在")
		return
	}
	if node.OwnerID == nil {
		sendRuleAckErr(ac, env.ID, "节点无归属用户")
		return
	}
	ownerID := *node.OwnerID
	u, err := db.GetUserByID(h.DB, ownerID)
	if err != nil {
		sendRuleAckErr(ac, env.ID, "归属用户不存在")
		return
	}
	if u.Disabled {
		sendRuleAckErr(ac, env.ID, "用户已被禁用")
		return
	}
	if u.ExpiresAt.Valid && u.ExpiresAt.Int64 > 0 && u.ExpiresAt.Int64 < time.Now().Unix() {
		sendRuleAckErr(ac, env.ID, "用户已过期")
		return
	}

	// Quota count + the whole batch insert in one BEGIN IMMEDIATE
	// transaction (audit C1): the batch is admitted against the count
	// read inside the transaction, and commits or rolls back as one.
	var allAffected []int64
	txErr := db.RunImmediateTx(context.Background(), h.DB, func(tx db.DBTX) error {
		total, _ := db.CountRulesForUser(tx, ownerID)
		if total+len(req.Rules) > u.MaxForwards {
			return &quotaError{msg: fmt.Sprintf("超出用户最大转发数（%d），当前 %d 条，迁入 %d 条", u.MaxForwards, total, len(req.Rules))}
		}
		for _, r := range req.Rules {
			exitHost := r.DestIP
			if r.DestHost != "" {
				exitHost = r.DestHost
			}
			if err := validateWSRuleExit(exitHost, r.DestPort, u.Role); err != nil {
				return err
			}
			name := r.Comment
			if name == "" {
				name = r.RuleName
			}
			rl := &db.Rule{
				NodeID:   ac.nodeID,
				OwnerID:  sql.NullInt64{Int64: ownerID, Valid: true},
				Name:     name,
				Proto:    r.Proto,
				ExitHost: exitHost,
				ExitPort: r.DestPort,
			}
			id, err := db.CreateRule(tx, rl)
			if err != nil {
				return fmt.Errorf("创建规则失败: %v", err)
			}
			rl.ID = id
			hop := db.HopInput{NodeID: ac.nodeID, Mode: db.NormalizeForwardMode(r.Mode), ViaNodeID: ac.nodeID}
			if r.SrcPort > 0 {
				hop.DesiredPort = r.SrcPort
			}
			_, _, affected, err := db.RegenerateRule(tx, rl, []db.HopInput{hop}, nil)
			if err != nil {
				return fmt.Errorf("生成规则失败: %v", err)
			}
			allAffected = append(allAffected, affected...)
		}
		return nil
	})
	if txErr != nil {
		sendRuleAckErr(ac, env.ID, txErr.Error())
		return
	}
	if h.Redispatch != nil {
		go h.Redispatch(allAffected)
	}
	ackP, _ := json.Marshal(wsproto.RuleCmdAck{OK: true})
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeRuleCmdAck, ID: env.ID, Payload: ackP})
}

func sendRuleAckErr(ac *agentConn, id, msg string) {
	ackP, _ := json.Marshal(wsproto.RuleCmdAck{OK: false, Error: msg})
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeRuleCmdAck, ID: id, Payload: ackP})
}
