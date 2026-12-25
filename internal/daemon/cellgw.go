package daemon

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"nft/internal/cellgw"
	"nft/internal/wsproto"
)

// CellgwManager owns the cellgw child process on behalf of the daemon.
// The panel pushes a cellgw_config frame; the manager persists it next
// to the daemon state, applies the gateway's nftables table (only when
// the pre-flight conflict scan is clean), (re)starts the child under a
// Supervisor, and answers status polls from the child's status file.
// The child is the same nft-agent binary re-invoked with the `cellgw`
// subcommand, so an agent upgrade upgrades the gateway with it, and a
// gateway crash can never take the forwarding daemon down (design §1).
//
// nftables wiring (this round): enabling renders + applies the
// `inet cellgw` table BEFORE the child starts; a blocking conflict, a
// non-root agent, or a missing nft binary aborts the enable, tears the
// child down, and surfaces the reason in Status() — never silently.
// Disabling or replacing the config removes / re-renders the table.
type CellgwManager struct {
	dir     string // <state dir>/cellgw
	exePath string

	// applier installs the nftables table; portsFn reports the listen
	// ports the node's forwarding rules already occupy (conflict scan
	// input). Both are fields so tests can substitute fakes.
	applier *cellgw.NftApplier
	portsFn func() map[int]string

	mu          sync.Mutex
	sup         *cellgw.Supervisor
	cancel      context.CancelFunc
	cfgRaw      []byte // last applied config (normalized), for change detect
	nftApplied  bool
	nftErr      string
	nftWarnings []cellgw.PortConflict
	reconciled  bool // kernel table existence probed once (audit M6)

	// dist owns the managed sing-box binary (official releases,
	// checksum-verified) the child's full-protocol exit runs on.
	dist *cellgw.SingBoxDistributor
}

// distributor lazily creates the sing-box distributor rooted under
// the cellgw state dir.
func (m *CellgwManager) distributor() *cellgw.SingBoxDistributor {
	if m.dist == nil {
		m.dist = cellgw.NewSingBoxDistributor(filepath.Join(m.dir, "singbox"))
	}
	return m.dist
}

// cellgwManager lazily creates the daemon's CellgwManager, rooted next
// to the daemon state file.
func (d *Daemon) cellgwManager() *CellgwManager {
	d.cellgwMu.Lock()
	defer d.cellgwMu.Unlock()
	if d.cellgw == nil {
		m := NewCellgwManager(filepath.Join(filepath.Dir(d.statePath), "cellgw"))
		m.portsFn = d.cellgwListenPorts
		d.cellgw = m
	}
	return d.cellgw
}

// cellgwListenPorts snapshots the listen ports the node's current
// forwarding ruleset occupies, labelled for conflict messages.
func (d *Daemon) cellgwListenPorts() map[int]string {
	owners, _ := d.SnapshotForDialer()
	merged, err := MergedRuleset(owners)
	if err != nil {
		return nil
	}
	out := make(map[int]string, len(merged))
	for _, r := range merged {
		if r.SrcPort <= 0 {
			continue
		}
		if _, taken := out[r.SrcPort]; taken {
			continue
		}
		who := "forwarding rule"
		if r.Comment != "" {
			who = "forwarding rule " + r.Comment
		} else if r.ID != "" {
			who = "forwarding rule " + r.ID
		}
		out[r.SrcPort] = who
	}
	return out
}

// NewCellgwManager creates the manager rooted at dir.
func NewCellgwManager(dir string) *CellgwManager {
	exe, err := os.Executable()
	if err != nil {
		exe = "/proc/self/exe"
	}
	return &CellgwManager{dir: dir, exePath: exe, applier: cellgw.NewNftApplier()}
}

// nftApplier returns the manager's applier, defaulting to the
// production one for literally-constructed managers (tests).
func (m *CellgwManager) nftApplier() *cellgw.NftApplier {
	if m.applier == nil {
		m.applier = cellgw.NewNftApplier()
	}
	return m.applier
}

func (m *CellgwManager) configPath() string { return filepath.Join(m.dir, "config.json") }
func (m *CellgwManager) statusPath() string { return filepath.Join(m.dir, "status.json") }

// Apply handles one cellgw_config push from the panel.
func (m *CellgwManager) Apply(push wsproto.CellgwConfig) {
	if !push.Enabled || len(push.Config) == 0 {
		m.Stop()
		return
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal(push.Config, &cfg); err != nil {
		log.Printf("cellgw: bad config from panel: %v", err)
		return
	}
	cfg.WorkDir = m.dir
	// sing-box distribution: link exits run full-protocol through a
	// managed sing-box. When the panel did not pin a binary path,
	// ensure the wanted release is installed (official GitHub
	// releases, sha256-verified against the published digest) and
	// point the child at it. Ensure is a no-op when the wanted
	// version is already installed, and on failure it returns the
	// previous binary (or "") with a state the panel shows — the
	// child then either runs the old version under its own label or
	// falls back to native ss/socks dialing, never a silent fake.
	needsSingBox := false
	for _, p := range cfg.Profiles {
		if p.ExitKind == cellgw.ExitSingBox {
			needsSingBox = true
		}
	}
	if needsSingBox && cfg.SingBoxPath == "" {
		ectx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		path, st := m.distributor().Ensure(ectx, cellgw.SingBoxWant{Version: cfg.SingBoxVersion, SHA256: cfg.SingBoxSHA256})
		cancel()
		if st.State == "error" || st.State == "checksum-mismatch" {
			log.Printf("cellgw: sing-box distribution: %s (want v%s)", st.Error, st.WantVersion)
		}
		if path != "" {
			cfg.SingBoxPath = path
		}
	}
	// GatewayIP defaults to the node's declared relay host when the
	// panel left it blank — filled by the caller through cfg already;
	// here we only normalize and compare.
	normalized, err := json.Marshal(cfg)
	if err != nil {
		log.Printf("cellgw: normalize config: %v", err)
		return
	}
	m.mu.Lock()
	m.reconcileNftLocked()
	changed := string(normalized) != string(m.cfgRaw)
	running := m.sup != nil
	nftApplied := m.nftApplied
	m.mu.Unlock()
	if running && !changed && nftApplied {
		return
	}

	// nftables first: render + conflict scan + apply for the default
	// profile. Any failure leaves the gateway OFF (child stopped,
	// table removed best-effort) with the reason in Status().
	prof, ok := cfg.Profile("default")
	if !ok && len(cfg.Profiles) == 1 {
		prof, ok = cfg.Profiles[0], true
	}
	if !ok {
		log.Printf("cellgw: config has no default profile; not starting")
		return
	}
	var existing map[int]string
	if m.portsFn != nil {
		existing = m.portsFn()
	}
	warnings, aerr := m.nftApplier().Apply(prof, existing)
	m.mu.Lock()
	m.nftWarnings = warnings
	m.mu.Unlock()
	if aerr != nil {
		log.Printf("cellgw: nft apply failed, gateway not started: %v", aerr)
		m.mu.Lock()
		m.nftErr = aerr.Error()
		m.nftApplied = false
		m.mu.Unlock()
		m.stopChild()
		if rerr := m.nftApplier().Remove(); rerr != nil {
			log.Printf("cellgw: nft cleanup after failed apply: %v", rerr)
		}
		return
	}
	m.mu.Lock()
	m.nftErr = ""
	m.nftApplied = true
	m.mu.Unlock()

	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		log.Printf("cellgw: mkdir %s: %v", m.dir, err)
		return
	}
	if err := os.WriteFile(m.configPath(), normalized, 0o600); err != nil {
		log.Printf("cellgw: write config: %v", err)
		return
	}
	m.mu.Lock()
	m.cfgRaw = normalized
	m.mu.Unlock()
	m.startLocked()
}

// startLocked (re)starts the supervised child. Callers hold no lock;
// the function takes m.mu for the swap.
func (m *CellgwManager) startLocked() {
	m.mu.Lock()
	if m.cancel != nil {
		m.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	memMB := 256
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal(m.cfgRaw, &cfg); err == nil {
		if p, ok := cfg.Profile("default"); ok && p.MemLimitMB > 0 {
			memMB = p.MemLimitMB
		}
	}
	sup := &cellgw.Supervisor{
		Name:       "cellgw",
		Args:       []string{m.exePath, "cellgw", "--config", m.configPath()},
		MemLimitMB: memMB,
	}
	m.sup = sup
	m.mu.Unlock()
	go sup.Run(ctx)
	log.Printf("cellgw: child started (supervisor, mem cap %dMB)", memMB)
}

// stopChild terminates the supervised child (if any) without touching
// the nftables table or the recorded config.
func (m *CellgwManager) stopChild() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	m.sup = nil
}

// RestoreExit forwards the panel's "restore configured exit" command
// to the child: it drops the control file the child polls for
// (cellgw.RequestRestore). The child may be down (supervisor restart
// window); the file is then consumed by the next child start, where a
// restore is a harmless no-op. Audit M4: this path did not exist and
// Service.RestoreExit was unreachable dead code.
func (m *CellgwManager) RestoreExit() {
	if err := cellgw.RequestRestore(m.dir); err != nil {
		log.Printf("cellgw: write restore request: %v", err)
		return
	}
	log.Printf("cellgw: restore-exit requested by panel")
}

// Stop terminates the child and removes the nftables table (panel
// disabled the gateway, or the config went away).
func (m *CellgwManager) Stop() {
	m.stopChild()
	m.mu.Lock()
	m.cfgRaw = nil
	m.nftApplied = false
	m.mu.Unlock()
	// Remove is attempted UNCONDITIONALLY (audit M6): the in-memory
	// nftApplied flag resets when the agent restarts, and v0.25.0
	// skipped the delete whenever the flag was false — leaking a live
	// table (853 locked down, REDIRECTs into a dead port) after any
	// agent restart followed by a panel disable. Remove is an
	// idempotent add+delete pair, so calling it when nothing was ever
	// applied is harmless.
	if m.applier != nil {
		if err := m.nftApplier().Remove(); err != nil {
			log.Printf("cellgw: nft remove on stop: %v", err)
			m.mu.Lock()
			m.nftErr = err.Error()
			m.mu.Unlock()
			return
		}
	}
	m.mu.Lock()
	m.nftErr = ""
	m.nftWarnings = nil
	m.mu.Unlock()
}

// reconcileNftLocked probes the kernel once for the actual cellgw
// table and corrects the in-memory applied flag (audit M6): after an
// agent restart the flag starts false even when a previous incarnation
// left the table installed, which used to make Stop skip the delete
// and Status under-report. Caller must hold m.mu.
func (m *CellgwManager) reconcileNftLocked() {
	if m.reconciled {
		return
	}
	m.reconciled = true
	if m.nftApplied {
		return
	}
	if exists, err := m.nftApplier().TableExists(); err == nil && exists {
		m.nftApplied = true
		log.Printf("cellgw: found leftover nft table from a previous agent run; tracking it as applied")
	}
}

// statusFileStale reports whether the child's status file is too old
// to testify that the child is alive. The child rewrites it every
// 10s; 30s of silence means the writer is gone (audit M6: a stale file
// used to make Status claim "running" indefinitely after a restart).
const statusFileStale = 30 * time.Second

// Status builds the cellgw_status payload for the panel: supervisor
// counters from here, the child's self-report from its status file,
// plus this manager's nftables apply state merged into the status JSON
// under "nft" so the panel card can show it without a schema change.
func (m *CellgwManager) Status() *wsproto.CellgwStatus {
	m.mu.Lock()
	m.reconcileNftLocked()
	sup := m.sup
	nftApplied := m.nftApplied
	nftErr := m.nftErr
	nftWarnings := m.nftWarnings
	m.mu.Unlock()
	st := &wsproto.CellgwStatus{}
	if sup != nil {
		st.Running = sup.Running()
		st.Restarts = sup.Restarts()
		st.LastError = sup.LastExit()
	}
	if b, err := os.ReadFile(m.statusPath()); err == nil {
		st.Status = json.RawMessage(b)
		if !st.Running {
			// The status file may testify for a live child whose
			// supervisor handle was lost (daemon restart) — but only
			// while it is fresh. A stale file is a dead child's
			// leftover, not evidence of life.
			fresh := false
			if fi, serr := os.Stat(m.statusPath()); serr == nil {
				fresh = time.Since(fi.ModTime()) < statusFileStale
			}
			var probe struct {
				Running bool `json:"running"`
			}
			if fresh && json.Unmarshal(b, &probe) == nil && probe.Running {
				st.Running = true
			}
		}
	}
	// Merge manager-owned state into the status JSON: the nftables
	// apply result and the sing-box distribution state, same pattern
	// as "nft" so the card needs no schema change.
	merged := map[string]any{}
	if len(st.Status) > 0 {
		_ = json.Unmarshal(st.Status, &merged)
	}
	dirty := false
	if nftApplied || nftErr != "" || len(nftWarnings) > 0 {
		nftObj := map[string]any{"applied": nftApplied}
		if nftErr != "" {
			nftObj["error"] = nftErr
		}
		if len(nftWarnings) > 0 {
			nftObj["warnings"] = nftWarnings
		}
		merged["nft"] = nftObj
		dirty = true
		if st.LastError == "" && nftErr != "" {
			st.LastError = nftErr
		}
	}
	if m.dist != nil {
		merged["singbox_dist"] = m.dist.State()
		dirty = true
	}
	if dirty && len(merged) > 0 {
		if b, err := json.Marshal(merged); err == nil {
			st.Status = json.RawMessage(b)
		}
	}
	if !st.Running && st.Status == nil {
		return nil // nothing to report; don't spam the panel
	}
	return st
}
