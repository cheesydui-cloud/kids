package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"nft/internal/netguard"
	"nft/internal/nft"
	"nft/internal/wsproto"
)

const (
	dialerPingInterval     = 10 * time.Second
	dialerCountersInterval = 5 * time.Second
	// A brief stall (panel busy, GC, a ruleset apply holding the write lock)
	// must not drop a live node. 90s is several missed pongs, not one.
	dialerReadTimeout    = 90 * time.Second
	dialerWriteTimeout   = 20 * time.Second
	dialerBackoffInitial = 1 * time.Second
	// Cap reconnect wait so a long-lived agent that drops after days (NAT
	// aging, reverse-proxy idle kill, panel restart) is back online within
	// ~15s rather than waiting a full minute at max backoff.
	dialerBackoffMax = 15 * time.Second
	// dialerStableSession is how long a post-hello_ack session must survive
	// before we treat it as healthy and reset the reconnect backoff. A short
	// window (10s) still avoids storming a panel that accepts then drops us,
	// while a healthy multi-day session that dies once reconnects immediately.
	dialerStableSession = 10 * time.Second
	// dialerWatchdogInterval is how often the serve loop checks that the
	// reader is still making progress. A hung TCP (middlebox half-open, no
	// FIN) would otherwise leave the agent "connected" forever with no
	// counters/ping reaching the panel — the watchdog forces a reconnect.
	dialerWatchdogInterval = 15 * time.Second
	// dialerWatchdogStale is the max age of the last successful read before
	// the watchdog tears the session down. Must exceed dialerReadTimeout so
	// a single slow frame does not false-trigger. Stays at 2 minutes so a
	// silent socket reconnects as the progress stall (also 2 minutes) is
	// about to exit a wedged process; pings still refresh progress, so the
	// watchdog wins when the loop itself is still scheduling.
	dialerWatchdogStale = 120 * time.Second
	// dialerTCPKeepAlive probes the TCP layer so middleboxes that silently
	// drop idle sockets surface a reset instead of a half-open forever.
	// Interval is short enough to catch NAT aging (~30–60s on some clouds)
	// while staying well under typical panel read/ping budgets.
	dialerTCPKeepAlive = 15 * time.Second
	// dialerPingFailLimit ends the session after this many consecutive ping
	// write failures. A single blip stays up; a dead socket must not sit
	// in the serve loop until the read watchdog happens to notice.
	dialerPingFailLimit = 3
	// dialerProgressStall is how long Run may go without a dial attempt, a
	// successful read, or a successful ping. Past it the process exits so
	// systemd can start a clean one. The in-session watchdog reconnects a
	// silent socket while this loop is still scheduling; this exit covers a
	// dial or apply that never returns to Run.
	dialerProgressStall = 2 * time.Minute
	// dialerStallCheck is how often the progress watchdog wakes.
	dialerStallCheck = 5 * time.Second
)

const (
	probeV4Target = "8.8.8.8:80"
	probeV6Target = "[2001:4860:4860::8888]:80"
)

// Replaced in tests so a hello can carry a proxy without pointing the
// websocket dial at one.
var (
	controlProxyForHello = controlProxyFor
	reachableV4ForHello  = discoverReachableV4
)

// DialerConfig wires the dialer to its host daemon without import cycles.
// GetState/OnApply give the dialer read-and-write access to the
// owner-segmented state through plain function values so the test in
// dialer_test.go can substitute fakes without spinning up a daemon.
type DialerConfig struct {
	URL          string
	Token        string
	AgentVersion string
	AgentSHA     string
	PortRange    string

	// DeclaredRelayHost/DeclaredRelayHostV6 come from the daemon's
	// --relay-host/--relay-host-v6 flags. Non-empty values are sent with
	// every hello so the panel treats them as authoritative — see
	// hub.go's applyDeclaredRelayHosts.
	DeclaredRelayHost   string
	DeclaredRelayHostV6 string

	GetState func() (OwnerRuleset, AgentMeta)
	OnApply  func(ctx context.Context, rev string, rules []nft.Rule) (warning string, err error)

	// OnSession fires after hello_ack is accepted. The daemon uses it
	// to refresh the panel lease clock so a live session never expires.
	OnSession func()

	// OnHelloRejected fires when the panel answers hello with a
	// non-empty Error (unknown token, reinstalled panel). The daemon
	// drops the leftover panel segment immediately — waiting out the
	// lease would leave user entry ports open on a dead control plane.
	OnHelloRejected func()

	// OnMigrated is called after a successful migrate_rules handshake.
	// The daemon clears the tui segment so rules now live server-side only.
	OnMigrated func()

	// CountersFn returns counter samples as ordered frames since the
	// last call (audit E1: pre/post-flush epochs travel as separate
	// frames and must be sent in order). nil = skip counters.
	CountersFn func() [][]wsproto.CounterSample

	// CountersRequeue puts unsent frames back after a failed send, so
	// the bytes are re-reported next tick instead of being silently
	// lost (which would systematically undercount quota/billing).
	CountersRequeue func([][]wsproto.CounterSample)

	// SnapshotFn reads kernel totals and hop keys without moving the billing
	// cursor. nil answers the pull with an error so a missing reader is not
	// reported as an empty counters table.
	SnapshotFn func() (wsproto.CounterSnapshot, error)

	// OnConfigUpdate is called when the panel pushes pool_size and/or
	// panel lease, either via HelloAck on connect or via a config_update
	// frame at runtime. lease==0 means leave the current lease alone.
	OnConfigUpdate func(poolSize int, lease time.Duration)

	// DisconnectPath is where the last real drop is stored for the next
	// hello. Empty skips persistence (tests).
	DisconnectPath string

	// ResourceWarning is sampled on each periodic ping. Nil sends an empty
	// warning so the panel can still clear a stale one.
	ResourceWarning func() string
}

type upgradeResult struct {
	id  string
	ack wsproto.UpgradeAck
}

type Dialer struct {
	cfg DialerConfig

	upgradeCh chan upgradeResult

	cmdCh     chan wsproto.Envelope
	pendMu    sync.Mutex
	pending   map[string]chan wsproto.RuleCmdAck
	idSeq     atomic.Uint64
	connected atomic.Bool

	// nodeMu guards nodeID/nodeName set on successful hello_ack.
	nodeMu   sync.Mutex
	nodeID   int64
	nodeName string

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{} // closed when Run() returns

	// writeMu serializes websocket writes. coder/websocket allows one Read
	// beside Writes, but not two Writes at once. The serve loop and the
	// apply keepalive both write; an interleaved ping during a ruleset
	// push drops the control channel while nft keeps forwarding.
	writeMu sync.Mutex

	// applyMu serializes OnApply across every session of this Dialer
	// (audit C-1). applySeq is a generation number assigned in frame
	// receipt order; appliedSeq is the newest generation whose apply
	// committed. runApply checks the generation BEFORE applying and
	// drops a frame whose generation is not newer than the one already
	// on the data plane, so a stale ruleset can never overwrite a newer
	// one no matter how the apply goroutines are scheduled.
	applyMu    sync.Mutex
	applySeq   atomic.Uint64
	appliedSeq atomic.Uint64

	// upgradeInFlight is the agent-side upgrade single-flight (audit
	// C-3): two upgrades running at once would share the .prev backup
	// and pending marker, and one path's failure cleanup could delete
	// the other's rollback source.
	upgradeInFlight atomic.Bool

	// progress is the last time the reconnect loop did something useful
	// (a new attempt, a frame, a ping). The stall watchdog exits the
	// process when this stops moving, which covers a dial or apply that
	// never returns to Run.
	progress atomic.Int64
	// stallAfter and exitOnStall override the production stall policy.
	// Tests set them; the zero value uses dialerProgressStall and os.Exit.
	stallAfter  time.Duration
	exitOnStall func()
}

type applyDone struct {
	id      string
	payload []byte
	err     error
}

func NewDialer(cfg DialerConfig) *Dialer {
	return &Dialer{
		cfg:         cfg,
		upgradeCh:   make(chan upgradeResult, 1),
		cmdCh:       make(chan wsproto.Envelope, 16),
		pending:     make(map[string]chan wsproto.RuleCmdAck),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
		exitOnStall: func() { os.Exit(1) },
	}
}

func (d *Dialer) touchProgress() {
	d.progress.Store(time.Now().UnixNano())
}

func (d *Dialer) progressStalled(now time.Time) bool {
	last := d.progress.Load()
	if last == 0 {
		return false
	}
	limit := d.stallAfter
	if limit <= 0 {
		limit = dialerProgressStall
	}
	return now.Sub(time.Unix(0, last)) > limit
}

// progressStallLoop exits the process when the reconnect loop is wedged.
// A deadlocked dial or nft apply never returns to Run, the panel already
// shows the node offline, and systemd will not restart a process that is
// still "active". Exiting is what makes Restart=always fire.
func (d *Dialer) progressStallLoop(ctx context.Context, stop <-chan struct{}) {
	t := time.NewTicker(dialerStallCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.stop:
			return
		case <-stop:
			return
		case now := <-t.C:
			if !d.progressStalled(now) {
				continue
			}
			limit := d.stallAfter
			if limit <= 0 {
				limit = dialerProgressStall
			}
			log.Printf("dialer: no progress for %s; exiting so the service manager can restart", limit)
			if d.exitOnStall != nil {
				d.exitOnStall()
			}
			return
		}
	}
}

func (d *Dialer) Stop() {
	d.stopOnce.Do(func() { close(d.stop) })
}

// Done returns a channel that is closed when Run has fully returned.
// Callers use it to wait for goroutine teardown before tearing down
// shared state (e.g. the data plane) that the dialer's OnApply callback
// may still be writing to.
func (d *Dialer) Done() <-chan struct{} {
	return d.done
}

// IsConnected reports whether the dialer has an active session.
func (d *Dialer) IsConnected() bool {
	return d.connected.Load()
}

// NodeName returns the node name received from the server's hello_ack.
func (d *Dialer) NodeName() string {
	d.nodeMu.Lock()
	defer d.nodeMu.Unlock()
	return d.nodeName
}

// NodeID returns the node ID received from the server's hello_ack.
func (d *Dialer) NodeID() int64 {
	d.nodeMu.Lock()
	defer d.nodeMu.Unlock()
	return d.nodeID
}

// CreateRule sends a rule_create command to the server and blocks for the ack.
func (d *Dialer) CreateRule(ctx context.Context, req wsproto.RuleCreate) (wsproto.RuleCmdAck, error) {
	p, err := json.Marshal(req)
	if err != nil {
		return wsproto.RuleCmdAck{}, err
	}
	return d.sendCommand(ctx, wsproto.TypeRuleCreate, p)
}

// UpdateRule sends a rule_update command to the server and blocks for the ack.
func (d *Dialer) UpdateRule(ctx context.Context, req wsproto.RuleUpdate) (wsproto.RuleCmdAck, error) {
	p, err := json.Marshal(req)
	if err != nil {
		return wsproto.RuleCmdAck{}, err
	}
	return d.sendCommand(ctx, wsproto.TypeRuleUpdate, p)
}

// MigrateRules sends a migrate_rules command to the server and blocks for ack.
func (d *Dialer) MigrateRules(ctx context.Context, rules []nft.Rule) (wsproto.RuleCmdAck, error) {
	p, err := json.Marshal(wsproto.MigrateRules{Rules: rules})
	if err != nil {
		return wsproto.RuleCmdAck{}, err
	}
	return d.sendCommand(ctx, wsproto.TypeMigrateRules, p)
}

// EditRuleHop sends a rule_hop_edit to the server and blocks for the ack.
// The rule hop's port/mode/comment edit is authoritative server-side; this
// returns the server's verdict (ack.OK / ack.Error) so the TUI can show a
// precise success or failure (e.g. port conflict) instead of failing silently.
func (d *Dialer) EditRuleHop(ctx context.Context, e wsproto.RuleHopEdit) (wsproto.RuleCmdAck, error) {
	p, err := json.Marshal(e)
	if err != nil {
		return wsproto.RuleCmdAck{}, err
	}
	return d.sendCommand(ctx, wsproto.TypeRuleHopEdit, p)
}

// DeleteRule sends a rule_delete to the server and blocks for the ack.
func (d *Dialer) DeleteRule(ctx context.Context, ruleID int64) (wsproto.RuleCmdAck, error) {
	p, err := json.Marshal(wsproto.RuleDelete{RuleID: ruleID})
	if err != nil {
		return wsproto.RuleCmdAck{}, err
	}
	return d.sendCommand(ctx, wsproto.TypeRuleDelete, p)
}

// sendCommand writes a command frame tagged with a fresh request ID and waits
// for the matching RuleCmdAck (correlated by Envelope.ID) or ctx expiry. It
// fails fast when no session is up: with no serve loop draining cmdCh the send
// would otherwise block until the caller's timeout. This fast-fail also rejects
// commands during a reconnect-backoff gap (connected=false between sessions);
// the command is not queued for the next session, so retries belong to the
// caller (in this project the TUI user re-presses to retry). A disconnect
// mid-wait is surfaced by runOnce, which drains pending with a connection-lost
// ack.
func (d *Dialer) sendCommand(ctx context.Context, frameType string, payload json.RawMessage) (wsproto.RuleCmdAck, error) {
	if !d.connected.Load() {
		return wsproto.RuleCmdAck{}, errors.New("daemon 未连接面板")
	}
	id := "cmd-" + strconv.FormatUint(d.idSeq.Add(1), 36)
	resCh := make(chan wsproto.RuleCmdAck, 1)
	d.pendMu.Lock()
	d.pending[id] = resCh
	d.pendMu.Unlock()
	defer func() {
		d.pendMu.Lock()
		delete(d.pending, id)
		d.pendMu.Unlock()
	}()

	select {
	case d.cmdCh <- wsproto.Envelope{Type: frameType, ID: id, Payload: payload}:
	case <-ctx.Done():
		return wsproto.RuleCmdAck{}, ctx.Err()
	case <-d.stop:
		return wsproto.RuleCmdAck{}, errors.New("daemon 停止中")
	}
	select {
	case ack := <-resCh:
		return ack, nil
	case <-ctx.Done():
		return wsproto.RuleCmdAck{}, ctx.Err()
	case <-d.stop:
		return wsproto.RuleCmdAck{}, errors.New("daemon 停止中")
	}
}

// Run loops forever, dialing + serving + reconnecting with backoff.
// Returns when ctx is canceled or Stop() is called. Closes d.done on
// exit so external shutdown coordinators can wait for any in-flight
// OnApply (which writes nft rules) to finish before tearing down the
// data plane.
func (d *Dialer) Run(ctx context.Context) {
	defer close(d.done)
	stallStop := make(chan struct{})
	defer close(stallStop)
	go d.progressStallLoop(ctx, stallStop)
	backoff := dialerBackoffInitial
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.stop:
			return
		default:
		}
		d.touchProgress()
		sessionStart := time.Now()
		helloAcked, err := d.runOnceSafe(ctx)
		reason := classifyDialerEnd(err, helloAcked, time.Since(sessionStart))
		if shouldPersistDisconnect(reason) {
			saveDisconnect(d.cfg.DisconnectPath, reason, time.Now().Unix())
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("dialer: reconnect reason=%s duration=%s hello_acked=%v err=%v",
				reason, time.Since(sessionStart).Round(time.Millisecond), helloAcked, err)
		} else if err == nil {
			log.Printf("dialer: reconnect reason=%s duration=%s hello_acked=%v",
				reason, time.Since(sessionStart).Round(time.Millisecond), helloAcked)
		}
		// Reset backoff only when a session both got past hello_ack AND stayed
		// up long enough to count as stable. A node that's been authenticated
		// and serving for a while shouldn't pay a minute-long reconnect penalty
		// for one panel hiccup. But if the panel accepts hello and then drops us
		// immediately (dup node, post-auth policy reject, repeated apply panic),
		// resetting on every hello_ack would let us reconnect ~1s apart forever
		// and storm the panel -- so those short-lived sessions keep growing the
		// backoff, same as quick-fail sessions (bad token, dial refused).
		if helloAcked && time.Since(sessionStart) >= dialerStableSession {
			backoff = dialerBackoffInitial
		}
		sleep := jitter(backoff)
		d.touchProgress()
		select {
		case <-ctx.Done():
			return
		case <-d.stop:
			return
		case <-time.After(sleep):
		}
		backoff *= 2
		if backoff > dialerBackoffMax {
			backoff = dialerBackoffMax
		}
	}
}

// sendCounterFrames pushes one round of counter frames over ws, strictly
// in order (audit E1): a pre-flush epoch's totals must settle at the panel
// before the next epoch's, or the fold at the panel drops the older tail.
// A frame that fails to write is requeued so its bytes are re-reported
// instead of silently lost.
func (d *Dialer) sendCounterFrames(ctx context.Context, ws *websocket.Conn) {
	if d.cfg.CountersFn == nil {
		return
	}
	frames := d.cfg.CountersFn()
	for i, frame := range frames {
		cp, err := json.Marshal(wsproto.Counters{Samples: frame})
		if err != nil {
			log.Printf("dialer: marshal %s: %v", wsproto.TypeCounters, err)
			if d.cfg.CountersRequeue != nil {
				d.cfg.CountersRequeue(frames[i:])
			}
			return
		}
		if err := d.writeOne(ctx, ws, wsproto.Envelope{Type: wsproto.TypeCounters, Payload: cp}); err != nil {
			log.Printf("dialer: write %s: %v", wsproto.TypeCounters, err)
			if d.cfg.CountersRequeue != nil {
				d.cfg.CountersRequeue(frames[i:])
			}
			// Counters are best-effort periodic telemetry; a single
			// failed write on a flaky link should not tear the whole
			// control channel down. The reader will still detect a
			// truly dead conn.
			return
		}
	}
}

// flushFinalCounters makes one last counter push when a session ends by
// local shutdown (audit T2). Userspace counters live only in process
// memory, so without this frame a graceful exit dropped everything
// counted since the last periodic tick; only a hard kill loses that
// window now. The session ctx is already cancelled on this path, so the
// write runs on a fresh bounded context while the socket is still open
// (runOnce closes it only after returning).
func (d *Dialer) flushFinalCounters(ws *websocket.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), dialerWriteTimeout)
	defer cancel()
	d.sendCounterFrames(ctx, ws)
}

// classifyDialerEnd maps a session end to a short stable label so operators
// can grep journalctl for "reconnect reason=" without parsing free-form errors.
func classifyDialerEnd(err error, helloAcked bool, lived time.Duration) string {
	if err == nil {
		return "agent_stop"
	}
	if errors.Is(err, context.Canceled) {
		return "context_canceled"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "watchdog:"):
		return "watchdog_stale"
	case strings.HasPrefix(msg, "dial "):
		return "dial_fail"
	case strings.Contains(msg, "hello rejected"):
		return "hello_rejected"
	case strings.Contains(msg, "read hello_ack"):
		return "hello_timeout"
	case strings.Contains(msg, "write hello"):
		return "hello_write_fail"
	case strings.Contains(msg, "session panic"):
		return "session_panic"
	case strings.Contains(msg, "status = StatusGoingAway") || strings.Contains(msg, "StatusGoingAway"):
		return "panel_going_away"
	case strings.Contains(msg, "status = StatusNormalClosure") || strings.Contains(msg, "StatusNormalClosure"):
		return "panel_close"
	case strings.Contains(msg, "status = StatusPolicyViolation"):
		return "panel_policy"
	case strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "deadline exceeded"):
		if helloAcked {
			return "read_timeout"
		}
		return "dial_or_hello_timeout"
	case strings.Contains(msg, "connection reset") || strings.Contains(msg, "broken pipe") || strings.Contains(msg, "EOF"):
		if helloAcked {
			return "connection_drop"
		}
		return "dial_drop"
	case !helloAcked:
		return "pre_hello_fail"
	case lived < dialerStableSession:
		return "short_session"
	default:
		return "session_error"
	}
}

// runOnceSafe wraps runOnce with panic recovery so a single panic in a
// session does not kill the whole Dialer reconnect loop.
func (d *Dialer) runOnceSafe(ctx context.Context) (helloAcked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("dialer: session panic: %v", r)
			err = fmt.Errorf("session panic: %v", r)
		}
	}()
	return d.runOnce(ctx)
}

// runOnce dials, performs hello + optional register, then enters the
// read/write loop until disconnection. helloAcked is true when the session
// successfully completed hello_ack -- the caller uses this to reset the
// reconnect backoff so long-lived sessions don't pay a minute-long penalty
// after a single panel hiccup.
func (d *Dialer) runOnce(ctx context.Context) (helloAcked bool, err error) {
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	ws, _, err := websocket.Dial(dctx, d.cfg.URL, dialOptions())
	cancel()
	if err != nil {
		return false, fmt.Errorf("dial %s: %w", d.cfg.URL, err)
	}
	// Audit D6: a successful dial is the panel-reachability signal for
	// upgrade rollback counting — a start that never gets this far was
	// running during a panel outage and must not count as a failed
	// attempt of the new binary.
	noteUpgradePanelReachable()
	// The panel may push the upgrade binary inline over WS (~13MB); the default
	// read limit (32KB) would reject that frame and break upgrades.
	ws.SetReadLimit(64 << 20)
	defer ws.Close(websocket.StatusNormalClosure, "")

	_, currentMeta := d.cfg.GetState()
	probedV4, probedV6 := probeOutboundIPs()
	controlProxy := controlProxyForHello(d.cfg.URL)
	reachableV4 := ""
	if controlProxy != "" {
		reachableV4 = reachableV4ForHello(controlProxy)
	}
	discReason, discAt := loadDisconnect(d.cfg.DisconnectPath)
	helloPayload, err := json.Marshal(wsproto.Hello{
		NodeToken:            d.cfg.Token,
		AgentVersion:         d.cfg.AgentVersion,
		AgentSHA:             d.cfg.AgentSHA,
		OS:                   runtime.GOOS,
		Arch:                 runtime.GOARCH,
		LastAppliedRev:       currentMeta.LastAppliedRev,
		PortRange:            d.cfg.PortRange,
		ProbedV4:             probedV4,
		ProbedV6:             probedV6,
		ControlProxy:         controlProxy,
		ReachableV4:          reachableV4,
		DeclaredRelayHost:    d.cfg.DeclaredRelayHost,
		DeclaredRelayHostV6:  d.cfg.DeclaredRelayHostV6,
		LastDisconnectReason: discReason,
		LastDisconnectAt:     discAt,
		UpgradeRolledBack:    upgradeRolledBack(),
	})
	if err != nil {
		return false, fmt.Errorf("marshal hello: %w", err)
	}
	if err := d.writeOne(ctx, ws, wsproto.Envelope{Type: wsproto.TypeHello, ID: "hello-1", Payload: helloPayload}); err != nil {
		return false, fmt.Errorf("write hello: %w", err)
	}

	helloAck, err := readOne(ctx, ws, dialerReadTimeout)
	if err != nil {
		return false, fmt.Errorf("read hello_ack: %w", err)
	}
	if helloAck.Type != wsproto.TypeHelloAck {
		return false, fmt.Errorf("unexpected first reply %q", helloAck.Type)
	}
	var ha wsproto.HelloAck
	if err := json.Unmarshal(helloAck.Payload, &ha); err != nil {
		return false, fmt.Errorf("unmarshal hello_ack: %w", err)
	}
	if ha.Error != "" {
		if d.cfg.OnHelloRejected != nil {
			d.cfg.OnHelloRejected()
		}
		return false, fmt.Errorf("hello rejected: %s", ha.Error)
	}
	helloAcked = true
	if d.cfg.OnSession != nil {
		d.cfg.OnSession()
	}

	// Store node identity from the server for status queries.
	d.nodeMu.Lock()
	d.nodeID = ha.NodeID
	d.nodeName = ha.Name
	d.nodeMu.Unlock()

	if d.cfg.OnConfigUpdate != nil && (ha.PoolSize > 0 || ha.PanelLeaseSeconds > 0) {
		d.cfg.OnConfigUpdate(ha.PoolSize, time.Duration(ha.PanelLeaseSeconds)*time.Second)
	}

	// Migrate local tui rules to the server on first connect so they become
	// server-managed. On success, the callback clears the tui segment locally.
	owners, _ := d.cfg.GetState()
	if tuiRules := owners["tui"]; len(tuiRules) > 0 {
		migPayload, _ := json.Marshal(wsproto.MigrateRules{Rules: tuiRules})
		if err := d.writeOne(ctx, ws, wsproto.Envelope{
			Type:    wsproto.TypeMigrateRules,
			ID:      "migrate-1",
			Payload: migPayload,
		}); err != nil {
			log.Printf("dialer: write migrate_rules: %v", err)
		} else {
			migAck, err := readOne(ctx, ws, dialerReadTimeout)
			if err != nil {
				log.Printf("dialer: read migrate_rules ack: %v", err)
			} else if migAck.Type == wsproto.TypeRuleCmdAck {
				var ack wsproto.RuleCmdAck
				if err := json.Unmarshal(migAck.Payload, &ack); err == nil && ack.OK {
					if d.cfg.OnMigrated != nil {
						d.cfg.OnMigrated()
					}
				} else if err == nil && !ack.OK {
					log.Printf("dialer: migrate_rules rejected: %s", ack.Error)
				}
			}
		}
	}

	d.connected.Store(true)
	connDone := make(chan struct{})
	defer func() {
		close(connDone)
		d.connected.Store(false)
		// Wake any in-flight command waiters so they don't hang until their
		// own ctx times out; a fresher session can't deliver an ack tagged
		// with an ID minted on this dead connection.
		d.pendMu.Lock()
		for id, ch := range d.pending {
			select {
			case ch <- wsproto.RuleCmdAck{Error: "与面板的连接已断开"}:
			default:
			}
			delete(d.pending, id)
		}
		d.pendMu.Unlock()
		// Drain any command/upgrade frames still buffered but not yet written
		// to this (now dead) connection. cmdCh/upgradeCh live for the whole
		// Dialer, so a leftover frame here would otherwise be replayed on the
		// next session -- carrying an ID minted on the dead connection whose
		// waiter has already been released above, causing a duplicate
		// rule_create/upgrade the caller never learns about.
		for {
			select {
			case <-d.cmdCh:
			case <-d.upgradeCh:
			default:
				goto drained
			}
		}
	drained:
	}()

	// Reader runs in its own goroutine because ws.Read blocks; the serve
	// loop pulls frames via readCh + errors via errCh. errCh is buffered
	// (1) so the reader can always push its terminal error and exit even
	// after the serve loop has already returned and stopped draining.
	readCh := make(chan wsproto.Envelope, 4)
	errCh := make(chan error, 1)
	// The reader runs on its own context, NOT the session ctx: a
	// coder/websocket Read whose context is cancelled closes the
	// connection, which would make the graceful-exit final counters
	// flush (audit T2) write to a dead socket. The serve loop owns the
	// shutdown order instead — flush first, then runOnce's deferred
	// ws.Close ends the reader.
	readCtx, readCancel := context.WithCancel(context.Background())
	defer readCancel()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("dialer: reader panic: %v", r)
				errCh <- fmt.Errorf("reader panic: %v", r)
			}
		}()
		for {
			env, err := readOne(readCtx, ws, dialerReadTimeout)
			if err != nil {
				errCh <- err
				return
			}
			readCh <- env
		}
	}()
	pingT := time.NewTicker(dialerPingInterval)
	defer pingT.Stop()
	countersT := time.NewTicker(dialerCountersInterval)
	defer countersT.Stop()
	watchdogT := time.NewTicker(dialerWatchdogInterval)
	defer watchdogT.Stop()
	// lastRead tracks the last successful frame so a half-open TCP that never
	// errors can still be detected. Updated on every env from readCh.
	lastRead := time.Now()
	// sessCtx dies with this session. Apply runs off the serve loop so a
	// dropped socket can reconnect while nft is still working; cancelling
	// sessCtx asks that work to stop.
	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()
	applyCh := make(chan applyDone, 4)
	pingFails := 0

	for {
		select {
		case <-ctx.Done():
			d.flushFinalCounters(ws)
			return helloAcked, ctx.Err()
		case <-d.stop:
			d.flushFinalCounters(ws)
			return helloAcked, nil
		case err := <-errCh:
			return helloAcked, err
		case res := <-applyCh:
			if res.err != nil {
				log.Printf("dialer: marshal %s: %v", wsproto.TypeApplyAck, res.err)
				continue
			}
			if err := d.writeOne(ctx, ws, wsproto.Envelope{Type: wsproto.TypeApplyAck, ID: res.id, Payload: res.payload}); err != nil {
				return helloAcked, err
			}
			d.touchProgress()
		case env := <-readCh:
			lastRead = time.Now()
			d.touchProgress()
			pingFails = 0
			switch env.Type {
			case wsproto.TypeApplyRuleset:
				var ar wsproto.ApplyRuleset
				if err := json.Unmarshal(env.Payload, &ar); err != nil {
					log.Printf("dialer: unmarshal %s: %v", env.Type, err)
					continue
				}
				// Apply off the serve loop. A synchronous OnApply used to
				// block this select, so a socket that died mid-apply never
				// reached the reconnect loop and the panel stayed offline.
				// Pings still go out during the apply so the panel's read
				// timeout does not cut a long ruleset push.
				id := env.ID
				rev := ar.Rev
				rules := append([]nft.Rule(nil), ar.Rules...)
				seq := d.applySeq.Add(1)
				go d.runApply(sessCtx, ws, applyCh, id, rev, rules, seq)
			case wsproto.TypeUpgrade:
				var u wsproto.Upgrade
				if err := json.Unmarshal(env.Payload, &u); err != nil {
					log.Printf("dialer: unmarshal %s: %v", env.Type, err)
					continue
				}
				id := env.ID
				safeGo(func() {
					ack := d.handleUpgrade(ctx, u)
					select {
					case d.upgradeCh <- upgradeResult{id: id, ack: ack}:
					default:
					}
				})
			case wsproto.TypeProbe:
				var p wsproto.Probe
				if err := json.Unmarshal(env.Payload, &p); err != nil {
					log.Printf("dialer: unmarshal %s: %v", env.Type, err)
					continue
				}
				id := env.ID
				safeGo(func() {
					ack := doProbe(p.Target, p.Mode)
					raw, _ := json.Marshal(ack)
					select {
					case d.cmdCh <- wsproto.Envelope{Type: wsproto.TypeProbeAck, ID: id, Payload: raw}:
					default:
					}
				})
			case wsproto.TypeCounterSnapshot:
				id := env.ID
				safeGo(func() {
					var snap wsproto.CounterSnapshot
					var err error
					if d.cfg.SnapshotFn == nil {
						snap.Error = "snapshot unavailable"
					} else {
						snap, err = d.cfg.SnapshotFn()
						if err != nil && snap.Error == "" {
							snap.Error = err.Error()
						}
					}
					raw, merr := json.Marshal(snap)
					if merr != nil {
						log.Printf("dialer: marshal %s: %v", wsproto.TypeCounterSnapshotAck, merr)
						return
					}
					select {
					case d.cmdCh <- wsproto.Envelope{Type: wsproto.TypeCounterSnapshotAck, ID: id, Payload: raw}:
					default:
						log.Printf("dialer: counter snapshot reply dropped")
					}
				})
			case wsproto.TypePullLogs:
				id := env.ID
				raw, err := json.Marshal(wsproto.Logs{Lines: RecentLogs()})
				if err != nil {
					log.Printf("dialer: marshal %s: %v", wsproto.TypeLogs, err)
					continue
				}
				select {
				case d.cmdCh <- wsproto.Envelope{Type: wsproto.TypeLogs, ID: id, Payload: raw}:
				default:
					log.Printf("dialer: pull_logs reply dropped")
				}
			case wsproto.TypePong:
				// reset is implicit; readOne uses fresh deadline each call
			case wsproto.TypeError:
				log.Printf("dialer: server error frame: %s", string(env.Payload))
			case wsproto.TypeConfigUpdate:
				var cu wsproto.ConfigUpdate
				if err := json.Unmarshal(env.Payload, &cu); err != nil {
					log.Printf("dialer: unmarshal %s: %v", env.Type, err)
					continue
				}
				if d.cfg.OnConfigUpdate != nil {
					d.cfg.OnConfigUpdate(cu.PoolSize, time.Duration(cu.PanelLeaseSeconds)*time.Second)
				}
			case wsproto.TypeRuleCmdAck:
				var ack wsproto.RuleCmdAck
				if err := json.Unmarshal(env.Payload, &ack); err != nil {
					log.Printf("dialer: unmarshal %s: %v", env.Type, err)
					continue
				}
				d.pendMu.Lock()
				if ch, ok := d.pending[env.ID]; ok {
					select {
					case ch <- ack:
					default:
					}
				}
				d.pendMu.Unlock()
			}
		case <-watchdogT.C:
			// Half-open / silent-dead links: no frame for dialerWatchdogStale.
			// Force the session to end so Run() reconnects with a fresh dial.
			if time.Since(lastRead) > dialerWatchdogStale {
				return helloAcked, fmt.Errorf("watchdog: no read for %v (stale threshold %v)", time.Since(lastRead).Round(time.Second), dialerWatchdogStale)
			}
		case <-pingT.C:
			warn := ""
			if d.cfg.ResourceWarning != nil {
				warn = d.cfg.ResourceWarning()
			}
			pp, err := json.Marshal(wsproto.Ping{TS: time.Now().UnixMilli(), ResourceWarning: &warn})
			if err != nil {
				log.Printf("dialer: marshal %s: %v", wsproto.TypePing, err)
				continue
			}
			if err := d.writeOne(ctx, ws, wsproto.Envelope{Type: wsproto.TypePing, ID: "ping-" + strconv.FormatInt(time.Now().UnixMilli(), 36), Payload: pp}); err != nil {
				// One failed ping write on a flaky link is usually transient.
				// Several in a row means the socket is dead and the reader has
				// not noticed yet; end the session so Run dials again.
				pingFails++
				log.Printf("dialer: write %s: %v", wsproto.TypePing, err)
				if pingFails >= dialerPingFailLimit {
					return helloAcked, fmt.Errorf("ping write failed %d times: %w", pingFails, err)
				}
				continue
			}
			pingFails = 0
			d.touchProgress()
		case <-countersT.C:
			d.sendCounterFrames(ctx, ws)
		case res := <-d.upgradeCh:
			ap, _ := json.Marshal(res.ack)
			if err := d.writeOne(ctx, ws, wsproto.Envelope{Type: wsproto.TypeUpgradeAck, ID: res.id, Payload: ap}); err != nil {
				return helloAcked, err
			}
		case env := <-d.cmdCh:
			if err := d.writeOne(ctx, ws, env); err != nil {
				return helloAcked, err
			}
		}
	}
}

// applyRulesetSerialized runs OnApply under applyMu and enforces the
// generation order (audit C-1): a frame whose generation is not newer
// than the newest committed apply is dropped without touching the data
// plane — the plane is already strictly newer, so the frame is acked
// OK and the panel's dispatch completes against the newer state.
func (d *Dialer) applyRulesetSerialized(ctx context.Context, seq uint64, rev string, rules []nft.Rule) (warning string, err error) {
	d.applyMu.Lock()
	defer d.applyMu.Unlock()
	if seq <= d.appliedSeq.Load() {
		log.Printf("dialer: dropping stale apply_ruleset rev=%s seq=%d (already applied seq=%d)", rev, seq, d.appliedSeq.Load())
		return "", nil
	}
	if d.cfg.OnApply != nil {
		warning, err = d.cfg.OnApply(ctx, rev, rules)
		if err != nil {
			return "", err
		}
	}
	d.appliedSeq.Store(seq)
	return warning, nil
}

// runApply executes OnApply away from the serve select and posts the ack.
// sessCtx is cancelled when the session ends, so a dropped connection
// reconnects without waiting for nft to finish.
func (d *Dialer) runApply(sessCtx context.Context, ws *websocket.Conn, applyCh chan applyDone, id, rev string, rules []nft.Rule, seq uint64) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("dialer: apply panic: %v", r)
			ap, _ := json.Marshal(wsproto.ApplyAck{Rev: rev, OK: false, Error: fmt.Sprintf("apply panic: %v", r)})
			select {
			case applyCh <- applyDone{id: id, payload: ap}:
			case <-sessCtx.Done():
			case <-d.stop:
			}
		}
	}()
	kaCtx, kaCancel := context.WithCancel(sessCtx)
	defer kaCancel()
	safeGo(func() {
		ticker := time.NewTicker(dialerPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-kaCtx.Done():
				return
			case <-ticker.C:
				pp, err := json.Marshal(wsproto.Ping{TS: time.Now().UnixMilli()})
				if err != nil {
					continue
				}
				if err := d.writeOne(kaCtx, ws, wsproto.Envelope{Type: wsproto.TypePing, ID: "ping-ka-" + strconv.FormatInt(time.Now().UnixMilli(), 36), Payload: pp}); err != nil {
					return
				}
				d.touchProgress()
			}
		}
	})
	ok := true
	errMsg := ""
	warning, applyErr := d.applyRulesetSerialized(sessCtx, seq, rev, rules)
	if applyErr != nil {
		ok = false
		errMsg = applyErr.Error()
	}
	kaCancel()
	ap, err := json.Marshal(wsproto.ApplyAck{Rev: rev, OK: ok, Error: errMsg, Warning: warning})
	select {
	case applyCh <- applyDone{id: id, payload: ap, err: err}:
	case <-sessCtx.Done():
	case <-d.stop:
	}
}

func readOne(ctx context.Context, ws *websocket.Conn, timeout time.Duration) (wsproto.Envelope, error) {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, b, err := ws.Read(rctx)
	if err != nil {
		return wsproto.Envelope{}, err
	}
	var env wsproto.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return wsproto.Envelope{}, err
	}
	return env, nil
}

func (d *Dialer) writeOne(ctx context.Context, ws *websocket.Conn, env wsproto.Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, dialerWriteTimeout)
	defer cancel()
	return ws.Write(wctx, websocket.MessageText, b)
}

func jitter(d time.Duration) time.Duration {
	delta := float64(d) * 0.2
	return d + time.Duration((rand.Float64()*2-1)*delta)
}

// probeLookupIP is a test seam for doProbe's resolver.
var probeLookupIP = net.LookupIP

// doProbe dials a probe target. The target arrives from the panel,
// where a non-admin only needs a node grant to name one — so the agent
// applies the shared public-only destination guard itself (audit A3):
// every resolved address must pass netguard's user tier, and the dial
// uses a checked address literal so the checked set is the dialed set.
func doProbe(target string, mode string) wsproto.ProbeAck {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return wsproto.ProbeAck{Error: "目标格式应为 host:port"}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return wsproto.ProbeAck{Error: "目标端口无效"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	ips, err := netguard.CheckHost(ctx, host, netguard.TierUser, func(ctx context.Context, h string) ([]net.IP, error) {
		return probeLookupIP(h)
	})
	cancel()
	if err != nil {
		return wsproto.ProbeAck{Error: err.Error()}
	}
	return probeDial(ips[0].String(), port, mode)
}

// probeDial performs the timed dial to an already-validated address and
// applies the probe result semantics (in rtt mode a refused SYN still
// proves reachability and counts as a latency sample).
func probeDial(ip string, port int, mode string) wsproto.ProbeAck {
	start := time.Now()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(port)), 5*time.Second)
	elapsed := time.Since(start)
	if err != nil {
		// RTT mode: a refused SYN still reached the host, so count that as
		// latency. Timeout / no-route stay failures.
		if mode == "rtt" && isRefused(err) {
			return wsproto.ProbeAck{OK: true, Latency: int(elapsed.Milliseconds())}
		}
		return wsproto.ProbeAck{Error: err.Error()}
	}
	conn.Close()
	return wsproto.ProbeAck{OK: true, Latency: int(elapsed.Milliseconds())}
}

func isRefused(err error) bool {
	if err == nil {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		err = op.Err
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// probeOutboundIP dials target over the given UDP network ("udp4" or "udp6")
// and returns the local address the OS routing table picked for it. A UDP
// dial never sends a packet — this is a pure local route lookup, so it works
// even when target itself is unreachable or firewalled. Returns "" if the
// family has no usable route (e.g. no IPv6 connectivity at all).
func probeOutboundIP(network, target string) string {
	conn, err := net.DialTimeout(network, target, 2*time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	host, _, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil {
		return ""
	}
	return host
}

// probeOutboundIPs returns this host's best-guess v4/v6 outbound addresses.
// Re-probed fresh on every call (cheap — no packets sent) so a network change
// between reconnects is picked up without an agent restart.
func probeOutboundIPs() (v4, v6 string) {
	return probeOutboundIP("udp4", probeV4Target), probeOutboundIP("udp6", probeV6Target)
}

// dialOptions enables TCP keepalive on the underlying connection so silent
// middlebox drops surface as resets instead of half-open forever (the
// application-level watchdog still covers the case where keepalives are
// filtered). NetDial/NetDialContext leave TLS/proxy handling to coder/websocket.
func dialOptions() *websocket.DialOptions {
	nd := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: dialerTCPKeepAlive,
	}
	return &websocket.DialOptions{
		HTTPClient: &http.Client{
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				DialContext:         nd.DialContext,
				ForceAttemptHTTP2:   true,
				MaxIdleConns:        4,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 15 * time.Second,
			},
		},
	}
}
