package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"nft/internal/cellgw"
	"nft/internal/forward"
	"nft/internal/nft"
	"nft/internal/resolver"
	"nft/internal/tc"
	"nft/internal/wsproto"
)

const (
	DefaultSocketPath = "/var/run/nft.sock"
	DefaultStatePath  = "/var/lib/nft/state.json"
	DefaultGroupName  = "nft"

	// defaultPanelLease is how long a connected agent keeps panel-pushed
	// listens after the WebSocket dies. Long enough that a panel
	// restart, upgrade, or overnight reboot does not flap entry ports;
	// a reinstalled panel still drops immediately via hello reject.
	defaultPanelLease = 24 * time.Hour
	// panelLeaseTick is how often the lease loop re-checks the last
	// successful panel session. Must be well under defaultPanelLease.
	panelLeaseTick = 15 * time.Second
)

// safeGo starts a goroutine with panic recovery so a background crash does
// not bring down the whole daemon.
func safeGo(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("daemon: goroutine panic: %v", r)
			}
		}()
		fn()
	}()
}

// Config wires the daemon's external dependencies. Fields not set are
// filled from the Default* constants by New so a zero-value Config
// "just works" in production.
type Config struct {
	SocketPath string
	StatePath  string
	GroupName  string

	// Dataplane is the kernel+userspace forwarding backend. Production
	// defaults to forward.New (wired with Iface); tests inject a fake.
	Dataplane Dataplane

	// LegacyPaths configures where to look for the three pre-daemon state
	// files (TUI rules.json, agent-state.json, embedded-agent-state.json).
	// Production defaults populated by New; tests inject a temp dir.
	LegacyPaths LegacyMigrationPaths
	Iface       string

	// ConnectURL, when non-empty, makes the daemon dial out to a panel
	// WebSocket endpoint (e.g. wss://panel/v1/agents). When empty the
	// daemon stays in tui/server-local mode and only serves its unix
	// socket. ConnectToken is the bearer credential sent in the hello
	// frame; required when ConnectURL is set.
	ConnectURL   string
	ConnectToken string
	PortRange    string

	// DeclaredRelayHost/DeclaredRelayHostV6, when set, are sent with every
	// hello as the authoritative data-plane address for this node — see
	// cmd/nft-agent's --relay-host/--relay-host-v6 flags.
	DeclaredRelayHost   string
	DeclaredRelayHostV6 string
}

// New constructs a Daemon ready to Bootstrap and Run. Dataplane defaults to
// the production forward backend wired with the resolved iface.
func New(cfg Config) (*Daemon, error) {
	if cfg.SocketPath == "" {
		cfg.SocketPath = DefaultSocketPath
	}
	if cfg.StatePath == "" {
		cfg.StatePath = DefaultStatePath
	}
	if cfg.GroupName == "" {
		cfg.GroupName = DefaultGroupName
	}
	if cfg.LegacyPaths == (LegacyMigrationPaths{}) {
		cfg.LegacyPaths = DefaultLegacyPaths()
	}
	iface := cfg.Iface
	if iface == "" {
		iface = tc.DefaultIface()
	}
	if iface != "" {
		if _, err := net.InterfaceByName(iface); err != nil {
			log.Printf("WARN: tc interface %q not found — bandwidth shaping disabled", iface)
			iface = ""
		}
	} else {
		log.Printf("WARN: no default-route interface detected — bandwidth shaping disabled (use --iface to set manually)")
	}
	if cfg.Dataplane == nil {
		cfg.Dataplane = forward.New(forward.Config{Iface: iface})
	}
	return &Daemon{
		socketPath:          cfg.SocketPath,
		statePath:           cfg.StatePath,
		groupName:           cfg.GroupName,
		dp:                  cfg.Dataplane,
		legacyPaths:         cfg.LegacyPaths,
		countersFn:          cfg.Dataplane.Counters,
		resolveFn:           defaultResolver(resolver.New()),
		connectURL:          cfg.ConnectURL,
		connectTok:          cfg.ConnectToken,
		portRange:           cfg.PortRange,
		declaredRelayHost:   cfg.DeclaredRelayHost,
		declaredRelayHostV6: cfg.DeclaredRelayHostV6,
		tcIface:             iface,
	}, nil
}

// downgradePanelRule turns a panel-pushed rule into a standalone tui rule:
// fresh local id, panel metadata cleared. Group shaping is dropped with it —
// the limit is priced by a panel-side grant that no longer governs this
// daemon — while the self-contained legacy per-rule cap is kept.
func downgradePanelRule(r nft.Rule) nft.Rule {
	r.ID = nft.NewRuleID()
	r.RuleID = 0
	r.RuleName = ""
	r.OwnerName = ""
	r.HopCount = 0
	r.ShapeGroup = 0
	r.RateMBytes = 0
	return r
}

// Bootstrap loads persisted state and re-applies it so the kernel ruleset
// reflects the last known good configuration immediately on daemon startup.
// Must be called before Run.
func (d *Daemon) Bootstrap() error {
	// If daemon's own state.json does not exist, this is potentially a
	// first-boot upgrade from the pre-daemon binaries — try importing
	// their legacy state files. We only attempt migration on first boot
	// so a later legacy file showing up after the daemon has been running
	// (e.g. a stale leftover) does not silently overwrite live state.
	if _, err := os.Stat(d.statePath); os.IsNotExist(err) {
		migrated, mErr := migrateLegacyState(d.legacyPaths)
		if mErr != nil {
			return fmt.Errorf("migrate legacy state: %w", mErr)
		}
		if len(migrated) > 0 {
			if err := SaveState(d.statePath, migrated, AgentMeta{}); err != nil {
				return fmt.Errorf("save migrated state: %w", err)
			}
		}
	}

	owners, meta, err := LoadState(d.statePath)
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}

	// Downgrade: when the daemon starts without a --connect config but has
	// rules in the "panel" segment (left from a previous connected session),
	// copy them to "tui" with server metadata cleared, then drop "panel".
	// This keeps the rules functional in standalone mode.
	if d.connectURL == "" && len(owners["panel"]) > 0 {
		downgraded := make([]nft.Rule, len(owners["panel"]))
		for i, r := range owners["panel"] {
			downgraded[i] = downgradePanelRule(r)
		}
		owners["tui"] = append(owners["tui"], downgraded...)
		delete(owners, "panel")
		meta.LastAppliedRev = ""
		if err := SaveState(d.statePath, owners, meta); err != nil {
			return fmt.Errorf("save downgraded state: %w", err)
		}
	}

	// Backfill: assign local IDs to any tui rules that lack one (left by
	// an older downgrade that did not generate IDs).
	if rules := owners["tui"]; len(rules) > 0 {
		patched := false
		for i := range rules {
			if rules[i].ID == "" {
				rules[i].ID = nft.NewRuleID()
				patched = true
			}
		}
		if patched {
			_ = SaveState(d.statePath, owners, meta)
		}
	}

	// Install the previous process's identity map before the startup flush.
	// The flush samples whatever the kernel still holds, and those bytes
	// belong to the ruleset that produced them.
	d.installHopKeys(meta.HopKeys)

	merged, err := MergedRuleset(owners)
	if err != nil {
		return fmt.Errorf("persisted state has conflict: %w", err)
	}
	var resolved []nft.Rule
	if len(merged) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		resolved, _, err = d.resolveFn(ctx, merged)
		if err != nil {
			log.Printf("bootstrap: partial DNS failure (will retry in refresh loop): %v", err)
		}
		// Apply only rules that resolved successfully; unresolved hosts
		// will be picked up by the periodic refresh loop.
		applyable, _ := partitionResolved(resolved)
		resolved = applyable
		if len(resolved) > 0 {
			if err := d.applySerialized(ctx, resolved); err != nil {
				return fmt.Errorf("bootstrap apply: %w", err)
			}
			// The flush succeeded, so the on-disk map must match the ruleset
			// now applied. A crash before the next write would otherwise
			// retag the new ruleset with the previous keys.
			meta.HopKeys = d.hopKeysSnapshot()
			if err := SaveState(d.statePath, owners, meta); err != nil {
				return fmt.Errorf("save hop keys: %w", err)
			}
		}
	}
	d.mu.Lock()
	d.owners = owners
	d.meta = meta
	if len(resolved) > 0 {
		d.lastResolved = append([]nft.Rule(nil), resolved...)
	}
	d.mu.Unlock()
	return nil
}

// Run is the main lifecycle: bootstrap -> listen -> serve -> block until ctx is
// cancelled. The socket file is removed on exit so subsequent runs do not
// hit a stale file. Returns nil on clean shutdown.
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.Bootstrap(); err != nil {
		return err
	}
	l, err := ListenSocket(d.socketPath, d.groupName)
	if err != nil {
		return err
	}
	defer os.Remove(d.socketPath)
	srv := &http.Server{Handler: d.Handler()}

	// systemd WatchdogSec + NOTIFY_SOCKET: keep the unit alive only while
	// this process is making progress. Without it, a hung daemon with
	// Restart=always stays "active" forever and never gets restarted.
	wdStop := make(chan struct{})
	defer close(wdStop)
	safeGo(func() { runSystemdWatchdog(wdStop) })

	serveErr := make(chan error, 1)
	safeGo(func() { serveErr <- srv.Serve(l) })

	safeGo(d.probeFirewallEnvironment)
	safeGo(func() { d.refreshLoop(ctx) })

	if d.connectURL != "" {
		ensureUnlimitedSystemdRestarts()
		safeGo(func() { d.runDialer(ctx) })
		safeGo(func() { d.panelLeaseLoop(ctx) })
	}

	var shutdownErr error
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Wait for the dialer goroutine to finish so any in-flight
		// SetPanelRuleset (which writes nft rules + shim INSERTs via
		// dp.Reconcile) completes before we proceed to dp.Close (shim
		// DELETEs, relay teardown). Without this, Close could race the
		// INSERT and leave the shim chain half-cleaned. Bounded by the
		// same 5s budget that srv.Shutdown gets — they run sequentially.
		if dl := d.dialer.Load(); dl != nil {
			dl.Stop()
			select {
			case <-dl.Done():
			case <-shutCtx.Done():
				log.Printf("daemon: dialer shutdown timeout — proceeding with data-plane close")
			}
		}
		shutdownErr = srv.Shutdown(shutCtx)
	case err := <-serveErr:
		if err == http.ErrServerClosed {
			shutdownErr = nil
		} else {
			shutdownErr = err
		}
	}
	if closeErr := d.closeSerialized(context.Background()); closeErr != nil {
		log.Printf("data-plane close: %v", closeErr)
	}
	return shutdownErr
}

// detectForwardDropNoShim returns true when the iptables FORWARD chain
// has a drop default policy AND no known shim was detected. Pure
// function so tests can drive it with fixture input.
func detectForwardDropNoShim(iptablesForwardListOutput string, detectedShims []string) bool {
	if iptablesForwardListOutput == "" {
		return false
	}
	if !strings.Contains(iptablesForwardListOutput, "policy DROP") {
		return false
	}
	return len(detectedShims) == 0
}

func (d *Daemon) probeFirewallEnvironment() {
	out, err := exec.Command("iptables", "-nL", "FORWARD").CombinedOutput()
	if err != nil {
		return // probe failed; silently skip — no signal to surface
	}
	var detected []string
	if d.dp != nil {
		if probed, ok := d.dp.(interface{ DetectedShims() []string }); ok {
			detected = probed.DetectedShims()
		}
	}
	if detectForwardDropNoShim(string(out), detected) {
		log.Printf("WARN: FORWARD chain has drop policy but no known firewall shim detected; " +
			"forwarded traffic may be blocked. supported shims: docker-user, ufw.")
	}
}

// refreshLoop periodically re-resolves and re-applies the ruleset on a
// configurable interval. It exits when ctx is Done.
func (d *Daemon) refreshLoop(ctx context.Context) {
	interval := dnsInterval()
	if interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := d.refreshOnce(ctx); err != nil {
				log.Printf("dns refresh: %v", err)
			}
		}
	}
}

// RunWithSignals is the production entry point: SIGINT / SIGTERM trigger a
// graceful shutdown via Run's context cancellation.
func (d *Daemon) RunWithSignals() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Printf("nft daemon: listening on %s", d.socketPath)
	return d.Run(ctx)
}

// envPanelLease is a per-node override (NFT_PANEL_LEASE). Empty / invalid
// means follow the panel setting or the 24h default.
func envPanelLease() time.Duration {
	if s := os.Getenv("NFT_PANEL_LEASE"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d
		}
	}
	return 0
}

func (d *Daemon) effectivePanelLease() time.Duration {
	if env := envPanelLease(); env > 0 {
		return env
	}
	if d.panelLease > 0 {
		return d.panelLease
	}
	return defaultPanelLease
}

// markPanelSeen records that this process currently has (or just got)
// a live panel session. Called from the dialer on hello_ack.
func (d *Daemon) markPanelSeen() {
	d.panelSeen.Store(time.Now().UnixNano())
}

// dropPanelRuleset tears down every panel-owned listen and forgets the
// last-applied rev so a later reconnect cannot skip the empty push.
// Used when hello is rejected (reinstalled panel, revoked token) and
// when the panel lease expires. TUI / standalone rules are left alone.
func (d *Daemon) dropPanelRuleset(reason string) {
	d.mu.Lock()
	n := len(d.owners["panel"])
	d.mu.Unlock()
	if n == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, _, _, err := d.reconcileOwners(ctx,
		func(candidate OwnerRuleset) {
			delete(candidate, "panel")
		},
		func(meta *AgentMeta) {
			meta.LastAppliedRev = ""
		},
		true,
	)
	if err != nil {
		log.Printf("daemon: drop panel ruleset (%s): %v", reason, err)
		return
	}
	log.Printf("daemon: dropped %d panel rule(s) (%s) — entry ports closed", n, reason)
}

// panelLeaseLoop watches the last live panel session. After the lease
// the kernel/userspace listens go away even if the panel never comes
// back to push an empty ruleset (reinstall, disk wipe, power loss).
// The clock starts at process start so an agent reboot while the panel
// is already dead still expires leftover listens.
func (d *Daemon) panelLeaseLoop(ctx context.Context) {
	if d.panelSeen.Load() == 0 {
		d.markPanelSeen()
	}
	tick := panelLeaseTick
	lease := d.effectivePanelLease()
	if lease < 2*time.Second && lease > 0 {
		tick = 50 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if dl := d.dialer.Load(); dl != nil && dl.IsConnected() {
				d.markPanelSeen()
				continue
			}
			seen := d.panelSeen.Load()
			if seen == 0 {
				d.markPanelSeen()
				continue
			}
			age := time.Since(time.Unix(0, seen))
			if age < d.effectivePanelLease() {
				continue
			}
			d.dropPanelRuleset(fmt.Sprintf("panel lease expired after %s", age.Round(time.Second)))
		}
	}
}

// SetPanelRuleset is invoked by the dialer when an apply_ruleset frame
// arrives. Thin wrapper over the unified write path so every panel-
// segment mutation funnels through reconcileOwners; rev is recorded in
// agent_meta.LastAppliedRev as part of the same SaveState transaction
// so a reconnect won't replay the same payload.
func (d *Daemon) SetPanelRuleset(ctx context.Context, rev string, rules []nft.Rule) (string, error) {
	_, unresolved, _, err := d.reconcileOwners(ctx,
		func(candidate OwnerRuleset) {
			if len(rules) == 0 {
				delete(candidate, "panel")
			} else {
				candidate["panel"] = append([]nft.Rule(nil), rules...)
			}
		},
		func(meta *AgentMeta) {
			if rev != "" {
				meta.LastAppliedRev = rev
			}
		},
		true,
	)
	if err != nil {
		return "", d.classifyWriteError(err)
	}
	return summarizeUnresolved(unresolved), nil
}

// summarizeUnresolved renders a short, human-readable note naming the rules
// whose target could not be resolved, for display as a node-level warning.
func summarizeUnresolved(rules []nft.Rule) string {
	if len(rules) == 0 {
		return ""
	}
	const maxList = 5
	parts := make([]string, 0, len(rules))
	for i, r := range rules {
		if i == maxList {
			break
		}
		parts = append(parts, fmt.Sprintf("端口 %d → %s", r.SrcPort, r.DestHost))
	}
	if len(rules) > maxList {
		parts = append(parts, fmt.Sprintf("等共 %d 条", len(rules)))
	}
	return fmt.Sprintf("%d 条规则的目标无法解析：%s", len(rules), strings.Join(parts, "，"))
}

// clearTuiSegment removes the "tui" segment after a successful migration
// to the server. Called from the dialer's OnMigrated callback.
func (d *Daemon) clearTuiSegment() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _, err := d.reconcileOwners(ctx,
		func(candidate OwnerRuleset) {
			delete(candidate, "tui")
		}, nil, true)
	if err != nil {
		log.Printf("daemon: clear tui segment after migration: %v", err)
	}
}

// newPanelDialer builds the control-channel dialer from the daemon's
// current flags. Each call returns a fresh Dialer; Run's stop channel
// is one-shot, so a supervisor restart must not reuse the old value.
func (d *Daemon) newPanelDialer() *Dialer {
	return NewDialer(DialerConfig{
		URL:                 d.connectURL,
		Token:               d.connectTok,
		AgentVersion:        agentVersion(),
		AgentSHA:            agentSHA(),
		PortRange:           d.portRange,
		DeclaredRelayHost:   d.declaredRelayHost,
		DeclaredRelayHostV6: d.declaredRelayHostV6,
		GetState:            d.SnapshotForDialer,
		OnApply:             d.SetPanelRuleset,
		OnSession: func() {
			d.markPanelSeen()
			NoteUpgradeHealthy()
		},
		DisconnectPath:  filepath.Join(filepath.Dir(d.statePath), "disconnect.json"),
		ResourceWarning: resourceWarning,
		OnHelloRejected: func() { d.dropPanelRuleset("hello rejected") },
		OnMigrated:      d.clearTuiSegment,
		CountersFn:      d.counterFrames,
		CountersRequeue: d.requeueCounterFrames,
		SnapshotFn:      d.snapshotCounters,
		OnConfigUpdate: func(poolSize int, lease time.Duration) {
			if lease > 0 {
				d.panelLease = lease
			}
			if dp, ok := d.dp.(*forward.Dataplane); ok {
				dp.SetPoolSize(poolSize)
			}
		},
		OnCellgwConfig: func(push wsproto.CellgwConfig) {
			// Fill GatewayIP from the node's declared/probed relay host
			// when the panel left it blank: foreign DNS answers must
			// point at the address phones can actually reach.
			if push.Enabled && len(push.Config) > 0 {
				var cfg cellgw.NodeConfig
				if err := json.Unmarshal(push.Config, &cfg); err == nil {
					changed := false
					for i := range cfg.Profiles {
						// The declared relay host may be a DOMAIN
						// (--relay-host accepts 地址/域名): resolve
						// it to an IPv4, never copy it raw into
						// GatewayIP (v0.25.3 — the raw copy made
						// the child reject its own config). When
						// resolution fails the field stays empty
						// and the child's error names the real
						// problem instead of a phantom bad IP.
						if cfg.Profiles[i].GatewayIP == "" && d.declaredRelayHost != "" {
							if ip := cellgw.ParseGatewayIP(d.declaredRelayHost); ip != "" {
								cfg.Profiles[i].GatewayIP = ip
								changed = true
							}
						}
					}
					if changed {
						if b, err := json.Marshal(cfg); err == nil {
							push.Config = b
						}
					}
				}
			}
			d.cellgwManager().Apply(push)
		},
		OnCellgwRestore: func() {
			d.cellgwManager().RestoreExit()
		},
		OnCellgwPrecheck: func(rawCfg json.RawMessage) {
			// Same GatewayIP fill as the config path: the checked
			// document may leave it blank, and "IP unknown" would
			// otherwise be reported as a conflict the operator cannot
			// act on.
			if len(rawCfg) > 0 && d.declaredRelayHost != "" {
				var cfg cellgw.NodeConfig
				if err := json.Unmarshal(rawCfg, &cfg); err == nil {
					changed := false
					for i := range cfg.Profiles {
						if cfg.Profiles[i].GatewayIP == "" {
							if ip := cellgw.ParseGatewayIP(d.declaredRelayHost); ip != "" {
								cfg.Profiles[i].GatewayIP = ip
								changed = true
							}
						}
					}
					if changed {
						if b, err := json.Marshal(cfg); err == nil {
							rawCfg = b
						}
					}
				}
			}
			d.cellgwManager().Precheck(rawCfg)
		},
		CellgwStatusFn: func() *wsproto.CellgwStatus {
			return d.cellgwManager().Status()
		},
	})
}

// runDialer keeps a dialer running until ctx is cancelled. Dialer.Run
// only returns on shutdown or on a panic recovered here; either way a
// still-living daemon starts another loop instead of staying offline
// with the process marked active.
func (d *Daemon) runDialer(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		dl := d.newPanelDialer()
		d.dialer.Store(dl)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			defer func() {
				if r := recover(); r != nil {
					log.Printf("dialer: supervisor recovered panic: %v", r)
				}
			}()
			dl.Run(ctx)
		}()
		select {
		case <-ctx.Done():
			dl.Stop()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				log.Printf("daemon: dialer stop timed out")
			}
			return
		case <-stopped:
			if ctx.Err() != nil {
				return
			}
			log.Printf("dialer: reconnect loop exited; starting a new one")
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}
}

// Dialer returns the currently-active Dialer, or nil when --connect
// was not set. Safe for concurrent read from goroutines outside Run.
func (d *Daemon) Dialer() *Dialer {
	return d.dialer.Load()
}

// SnapshotForDialer returns defensive copies of owners and meta so the
// dialer can read state without holding d.mu past the call boundary.
func (d *Daemon) SnapshotForDialer() (OwnerRuleset, AgentMeta) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cp := OwnerRuleset{}
	for k, v := range d.owners {
		cp[k] = append([]nft.Rule(nil), v...)
	}
	return cp, d.meta
}
