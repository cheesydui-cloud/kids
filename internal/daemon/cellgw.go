package daemon

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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

	mu               sync.Mutex
	observeWatchOnce sync.Once
	observeExpired   bool
	sup              *cellgw.Supervisor
	cancel           context.CancelFunc
	cfgRaw           []byte // last applied config (normalized), for change detect
	nftApplied       bool
	nftErr           string
	nftWarnings      []cellgw.PortConflict
	reconciled       bool // kernel table existence probed once (audit M6)

	// dist owns the managed sing-box binary (official releases,
	// checksum-verified) the child's full-protocol exit runs on.
	dist *cellgw.SingBoxDistributor

	// certDelivery is the receipt for the last panel-issued (ACME)
	// certificate pair pushed with a config frame: what arrived, when,
	// and the fingerprint the panel reconciles against.
	certDelivery *cellgwCertDelivery
	// precheck is the latest「启用前检查」node-side result, merged
	// into Status() so the panel card can render it.
	precheck *cellgwPrecheckResult
}

// cellgwCertDelivery is the agent-side receipt for a delivered ACME
// pair (merged into the status JSON under "cert_delivery").
type cellgwCertDelivery struct {
	OK          bool   `json:"ok"`
	Fingerprint string `json:"fingerprint,omitempty"`
	NotAfter    int64  `json:"not_after,omitempty"`
	DaysLeft    int    `json:"days_left,omitempty"`
	ReceivedAt  int64  `json:"received_at,omitempty"`
	Error       string `json:"error,omitempty"`
}

// Node-side「启用前检查」result (merged into the status JSON under
// "precheck"). All strings are operator-facing Chinese.
type cellgwPrecheckResult struct {
	At      int64                 `json:"at"`
	Ports   cellgwPrecheckSect    `json:"ports"`
	Cert    cellgwPrecheckCert    `json:"cert"`
	Exit    cellgwPrecheckSect    `json:"exit"`
	Gateway cellgwPrecheckGateway `json:"gateway"`
}

// cellgwPrecheckGateway echoes the GatewayIP of the probed document
// (after the server-side fill and this daemon's own declared-relay-
// host fallback) so the panel can reconcile what the child would
// actually run. It is reported as its OWN section: until v0.25.6 an
// empty GatewayIP was folded into the ports section as a blocking
// "conflict", hiding the real port verdict behind an IP problem.
type cellgwPrecheckGateway struct {
	OK     bool   `json:"ok"`
	IP     string `json:"ip"`
	Source string `json:"source,omitempty"`
	Host   string `json:"host,omitempty"`
	Detail string `json:"detail"`
}

type cellgwPrecheckSect struct {
	OK       bool     `json:"ok"`
	Detail   string   `json:"detail"`
	Blocking []string `json:"blocking,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

type cellgwPrecheckCert struct {
	OK          bool   `json:"ok"`
	Source      string `json:"source"`
	CertFile    string `json:"cert_file,omitempty"`
	Detail      string `json:"detail"`
	Fingerprint string `json:"fingerprint,omitempty"`
	NotAfter    int64  `json:"not_after,omitempty"`
	DaysLeft    int    `json:"days_left,omitempty"`
}

func (m *CellgwManager) certPath() string { return filepath.Join(m.dir, "cert.pem") }
func (m *CellgwManager) keyPath() string  { return filepath.Join(m.dir, "key.pem") }

// applyCertDelivery persists a panel-issued pair (ACME source) under
// the cellgw state dir, both files 0600, and records the receipt the
// panel reconciles against (fingerprint / expiry of what ARRIVED —
// not of what the panel thinks it sent). A half pair is an error and
// is never written.
func (m *CellgwManager) applyCertDelivery(push wsproto.CellgwConfig) {
	if push.CertPEM == "" && push.KeyPEM == "" {
		return
	}
	rec := &cellgwCertDelivery{ReceivedAt: time.Now().Unix()}
	defer func() {
		m.mu.Lock()
		m.certDelivery = rec
		m.mu.Unlock()
	}()
	if push.CertPEM == "" || push.KeyPEM == "" {
		rec.Error = "面板只下发了证书或私钥中的一个，配对不完整，已忽略"
		log.Printf("cellgw: cert delivery incomplete (cert %d bytes, key %d bytes)", len(push.CertPEM), len(push.KeyPEM))
		return
	}
	if _, err := tls.X509KeyPair([]byte(push.CertPEM), []byte(push.KeyPEM)); err != nil {
		rec.Error = fmt.Sprintf("下发的证书与私钥不配对或已损坏：%v", err)
		log.Printf("cellgw: cert delivery rejected: %v", err)
		return
	}
	st, err := cellgw.CertStatusFromPEM([]byte(push.CertPEM))
	if err != nil {
		rec.Error = err.Error()
		return
	}
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		rec.Error = fmt.Sprintf("创建证书目录失败：%v", err)
		return
	}
	writeAtomic := func(path, data string) error {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	}
	if err := writeAtomic(m.certPath(), push.CertPEM); err != nil {
		rec.Error = fmt.Sprintf("证书落盘失败：%v", err)
		return
	}
	if err := writeAtomic(m.keyPath(), push.KeyPEM); err != nil {
		rec.Error = fmt.Sprintf("私钥落盘失败：%v", err)
		return
	}
	rec.OK = true
	rec.Fingerprint = st.Fingerprint
	rec.NotAfter = st.NotAfter
	rec.DaysLeft = st.DaysLeft
	log.Printf("cellgw: acme cert delivered (fingerprint %s…, expires %s)", st.Fingerprint[:min(12, len(st.Fingerprint))], time.Unix(st.NotAfter, 0).Format("2006-01-02"))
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

func (m *CellgwManager) observeSincePath() string {
	return filepath.Join(m.dir, "observe_since.txt")
}

// observeMaxDuration bounds observation mode (audit D-observation).
const observeMaxDuration = 24 * time.Hour

// ensureObserveWatcher starts (once) the goroutine that auto-disables
// observation mode once it has been on for observeMaxDuration. The
// disable goes through Apply itself, so nft and the child config are
// re-rendered consistently.
func (m *CellgwManager) ensureObserveWatcher() {
	m.observeWatchOnce.Do(func() {
		go func() {
			t := time.NewTicker(10 * time.Minute)
			defer t.Stop()
			for range t.C {
				m.checkObserveExpiry()
			}
		}()
	})
}

func (m *CellgwManager) checkObserveExpiry() {
	b, err := os.ReadFile(m.observeSincePath())
	if err != nil {
		return
	}
	since, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil || time.Since(time.Unix(since, 0)) < observeMaxDuration {
		return
	}
	m.mu.Lock()
	raw := append([]byte(nil), m.cfgRaw...)
	m.mu.Unlock()
	if len(raw) == 0 {
		_ = os.Remove(m.observeSincePath())
		return
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return
	}
	changed := false
	for i := range cfg.Profiles {
		if cfg.Profiles[i].ObserveOnly {
			cfg.Profiles[i].ObserveOnly = false
			changed = true
		}
	}
	if !changed {
		_ = os.Remove(m.observeSincePath())
		return
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		return
	}
	log.Printf("cellgw: observation mode auto-disabled after %v (audit D-observation)", observeMaxDuration)
	m.Apply(wsproto.CellgwConfig{Enabled: true, Config: out})
	m.mu.Lock()
	m.observeExpired = true
	m.mu.Unlock()
}
func (m *CellgwManager) statusPath() string { return filepath.Join(m.dir, "status.json") }

// Apply handles one cellgw_config push from the panel.
func (m *CellgwManager) Apply(push wsproto.CellgwConfig) {
	// A delivered ACME pair is persisted even on a stop push: the
	// files are the node's copy of its certificate, and dropping them
	// just because the gateway is currently off would force a
	// re-issue on the next enable.
	m.applyCertDelivery(push)
	if !push.Enabled || len(push.Config) == 0 {
		m.Stop()
		return
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal(push.Config, &cfg); err != nil {
		// Audit D3: a parse failure used to be log-only — the old
		// child kept running the old config and the panel heard
		// nothing. Record the reason where Status() surfaces it.
		log.Printf("cellgw: bad config from panel: %v", err)
		m.mu.Lock()
		m.nftErr = fmt.Sprintf("面板下发的网关配置解析失败（子进程继续跑旧配置）: %v", err)
		m.mu.Unlock()
		return
	}
	cfg.WorkDir = m.dir
	// ACME-sourced profiles run on the managed pair this manager
	// holds: point their cert paths at the delivered files (the
	// panel-side document deliberately carries no local paths for
	// them). Only when a pair is actually on disk — otherwise leave
	// the paths empty and the child's validation names the real
	// problem instead of pointing at files that do not exist.
	if _, err := os.Stat(m.certPath()); err == nil {
		if _, err := os.Stat(m.keyPath()); err == nil {
			for i := range cfg.Profiles {
				if cfg.Profiles[i].CertSourceOrDefault() == cellgw.CertSourceACME {
					cfg.Profiles[i].CertFile = m.certPath()
					cfg.Profiles[i].KeyFile = m.keyPath()
				}
			}
		}
	}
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
	// Heal the document itself before it lands on disk (v0.25.10):
	// defaults + the loopback takeover rewrite, so config.json shows
	// the values the child will actually run with — not the panel's
	// pre-heal originals.
	cfg.ApplyDefaults()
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

	// Config file FIRST (audit D3): the pre-fix order applied the
	// nft table and only then wrote config.json, so a write failure
	// left new rules steering traffic to a child still running the
	// OLD config, with nft.applied=true claiming all was well. Now a
	// failed write aborts before the table changes, and the reason
	// is recorded in Status.
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		log.Printf("cellgw: mkdir %s: %v", m.dir, err)
		m.mu.Lock()
		m.nftErr = fmt.Sprintf("网关配置目录创建失败: %v", err)
		m.mu.Unlock()
		return
	}
	if err := os.WriteFile(m.configPath(), normalized, 0o600); err != nil {
		log.Printf("cellgw: write config: %v", err)
		m.mu.Lock()
		m.nftErr = fmt.Sprintf("网关配置写入失败（规则未变更，子进程继续跑旧配置）: %v", err)
		m.mu.Unlock()
		return
	}

	// nftables: render + conflict scan + apply for the default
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
	m.cfgRaw = normalized
	m.mu.Unlock()
	// Observation mode bookkeeping (audit D-observation): stamp the
	// moment observe mode was first applied; the watcher below turns
	// it off after 24h — an observing gateway is an open DNS +
	// takeover point for the whole internet, and it was found left
	// on for days in the field.
	if prof.ObserveOnly {
		if _, err := os.Stat(m.observeSincePath()); err != nil {
			_ = os.WriteFile(m.observeSincePath(), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o600)
		}
		m.ensureObserveWatcher()
	} else {
		_ = os.Remove(m.observeSincePath())
	}
	m.startLocked()
}

// childSwapTimeout bounds how long a generation swap waits for the
// outgoing supervisor to actually exit before the new child starts
// (v0.25.13). Cancelling alone was not enough: the old child could
// still be shutting down (or its supervisor mid-restart) while the
// new one started, and the two generations fought over the gateway's
// ports. The child itself dies by SIGKILL on cancel, so in practice
// Done closes immediately; the bound only guards a wedged child.
const childSwapTimeout = 5 * time.Second

// waitChildDone joins a cancelled supervisor, bounded.
func waitChildDone(sup *cellgw.Supervisor, timeout time.Duration) {
	if sup == nil {
		return
	}
	select {
	case <-sup.Done():
	case <-time.After(timeout):
		log.Printf("cellgw: previous child supervisor did not exit within %v; starting the new generation anyway", timeout)
	}
}

// startLocked (re)starts the supervised child. Callers hold no lock;
// the function takes m.mu for the swap.
func (m *CellgwManager) startLocked() {
	m.mu.Lock()
	oldSup, oldCancel := m.sup, m.cancel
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
	// Retire the previous generation BEFORE the new child starts
	// (v0.25.13): cancel and join it, so generations never overlap.
	// The outgoing child's own sing-box is a grandchild this cannot
	// reach — the new child reaps that orphan itself when it claims
	// the sing-box SOCKS port in buildExit.
	if oldCancel != nil {
		oldCancel()
	}
	waitChildDone(oldSup, childSwapTimeout)
	go sup.Run(ctx)
	log.Printf("cellgw: child started (supervisor, mem cap %dMB)", memMB)
}

// stopChild terminates the supervised child (if any) without touching
// the nftables table or the recorded config. It joins the supervisor
// (bounded) so the child is really gone when Stop/Apply proceeds —
// e.g. before the nftables table is removed under it.
func (m *CellgwManager) stopChild() {
	m.mu.Lock()
	sup, cancel := m.sup, m.cancel
	m.sup = nil
	m.cancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	waitChildDone(sup, childSwapTimeout)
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

// Precheck runs the node-side half of the panel's「启用前检查」
// against a config document (the operator's current form state — not
// necessarily saved) and stores the result for Status(). It never
// changes any state on the node: port probes only open-and-close
// listeners, the exit probe is a single TCP connect (or one HTTP GET
// for the direct exit's probe URL).
func (m *CellgwManager) Precheck(rawCfg []byte) {
	res := &cellgwPrecheckResult{At: time.Now().Unix()}
	var cfg cellgw.NodeConfig
	prof, ok := cellgw.ProfileConfig{}, false
	if err := json.Unmarshal(rawCfg, &cfg); err == nil {
		prof, ok = cfg.Profile("default")
		if !ok && len(cfg.Profiles) == 1 {
			prof, ok = cfg.Profiles[0], true
		}
	}
	if !ok {
		res.Ports = cellgwPrecheckSect{OK: false, Detail: "配置无法解析，检查不了端口"}
		res.Cert = cellgwPrecheckCert{OK: false, Detail: "配置无法解析，检查不了证书"}
		res.Exit = cellgwPrecheckSect{OK: false, Detail: "配置无法解析，检查不了出口"}
		res.Gateway = cellgwPrecheckGateway{OK: false, Detail: "配置无法解析，检查不了网关公网 IP"}
	} else {
		res.Ports = m.precheckPorts(prof)
		res.Cert = m.precheckCert(prof)
		res.Exit = m.precheckExit(prof)
		res.Gateway = precheckGateway(prof)
	}
	m.mu.Lock()
	m.precheck = res
	m.mu.Unlock()
	log.Printf("cellgw: precheck done (ports ok=%v, cert ok=%v, exit ok=%v)", res.Ports.OK, res.Cert.OK, res.Exit.OK)
}

func portOfAddr(addr string, def int) int {
	if addr == "" {
		return def
	}
	if _, p, err := net.SplitHostPort(addr); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// precheckGateway reports the probed document's GatewayIP as its
// own verdict (v0.25.6). The value arrives already filled by the
// server (its full source set) or by this daemon's declared-relay-
// host fallback; what remains empty here is a genuine gap, reported
// with its consequence — not as a port conflict.
func precheckGateway(prof cellgw.ProfileConfig) cellgwPrecheckGateway {
	if ip := strings.TrimSpace(prof.GatewayIP); ip != "" {
		return cellgwPrecheckGateway{
			OK: true, IP: ip, Source: prof.GatewayIPSource, Host: prof.GatewayIPSourceHost,
			Detail: fmt.Sprintf("网关公网 IP 已定：%s（国外域名会回答这个地址）", ip),
		}
	}
	return cellgwPrecheckGateway{
		OK:     false,
		Detail: "网关公网 IP 还定不下来：服务端下发与本机解析都没能给出节点公网地址，国外域名会没法回答给手机。请确认节点对外地址可解析，或在卡片里手填网关公网 IP",
	}
}

func (m *CellgwManager) precheckPorts(prof cellgw.ProfileConfig) cellgwPrecheckSect {
	sect := cellgwPrecheckSect{OK: true}
	var existing map[int]string
	if m.portsFn != nil {
		existing = m.portsFn()
	}
	dotPort := portOfAddr(prof.DoTAddr, 853)
	takeoverPort := portOfAddr(prof.TakeoverAddr, 15001)
	if who, ok := existing[dotPort]; ok {
		sect.Blocking = append(sect.Blocking, fmt.Sprintf("DoT 端口 %d 已被「%s」占用：网关的 DNS 监听会起不来。请先改掉那条转发规则，或在高级设置里换一个 DoT 端口", dotPort, who))
	}
	if who, ok := existing[takeoverPort]; ok {
		sect.Blocking = append(sect.Blocking, fmt.Sprintf("接管端口 %d 已被「%s」占用：被接管的连接会落错地方。请先改掉那条转发规则，或在高级设置里换接管端口", takeoverPort, who))
	}
	for _, p := range []int{80, 443} {
		if who, ok := existing[p]; ok {
			sect.Warnings = append(sect.Warnings, fmt.Sprintf("端口 %d 有转发规则（%s）：启用网关后，从白名单来源发往网关 IP 的 %d 端口连接会被网关接管，不再走这条转发", p, who, p))
		}
	}
	// NOTE: an empty GatewayIP is NOT a port problem and is not
	// reported here (v0.25.6) — it has its own precheck section
	// (precheckGateway). Folding it in used to mask the real port
	// verdict behind an unrelated IP gap.
	// Socket probes: only when the gateway child is not already the
	// one holding these ports.
	m.mu.Lock()
	running := m.sup != nil && m.sup.Running()
	m.mu.Unlock()
	if !running {
		dotAddr := prof.DoTAddr
		if dotAddr == "" {
			dotAddr = ":853"
		}
		if ln, err := net.Listen("tcp", dotAddr); err != nil {
			sect.Blocking = append(sect.Blocking, fmt.Sprintf("DoT 端口 %d 已被其它程序占用（%v）：请先停掉占用程序或换 DoT 端口", dotPort, err))
		} else {
			_ = ln.Close()
			if pc, err := net.ListenPacket("udp", dotAddr); err != nil {
				sect.Blocking = append(sect.Blocking, fmt.Sprintf("DoT 的 UDP 端口 %d 已被其它程序占用（%v）", dotPort, err))
			} else {
				_ = pc.Close()
			}
		}
	}
	if len(sect.Blocking) > 0 {
		sect.OK = false
		sect.Detail = sect.Blocking[0]
	} else if len(sect.Warnings) > 0 {
		sect.Detail = "无阻断冲突；有提示项，启用前请确认"
	} else {
		sect.Detail = fmt.Sprintf("DoT 端口 %d、接管端口 %d 均无冲突", dotPort, takeoverPort)
	}
	return sect
}

func (m *CellgwManager) precheckCert(prof cellgw.ProfileConfig) cellgwPrecheckCert {
	out := cellgwPrecheckCert{Source: prof.CertSourceOrDefault()}
	certFile, keyFile := prof.CertFile, prof.KeyFile
	var deliveryErr string
	if out.Source == cellgw.CertSourceACME {
		certFile, keyFile = m.certPath(), m.keyPath()
		m.mu.Lock()
		if m.certDelivery != nil && !m.certDelivery.OK {
			deliveryErr = m.certDelivery.Error
		}
		m.mu.Unlock()
	}
	out.CertFile = certFile
	if certFile == "" || keyFile == "" {
		if out.Source == cellgw.CertSourceACME {
			out.Detail = "面板自动签发的证书还没下发到本机：请等签发完成（卡片证书区会显示进度），或先点「立即签发」"
		} else {
			out.Detail = "证书或私钥文件路径还没填：请在高级设置里填节点本地的证书与私钥路径"
		}
		return out
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		if deliveryErr != "" {
			out.Detail = "面板下发证书失败：" + deliveryErr
			return out
		}
		out.Detail = fmt.Sprintf("证书文件 %s 在本机不存在或不可读（%v）：请确认文件放对了位置", certFile, err)
		return out
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		out.Detail = fmt.Sprintf("私钥文件 %s 在本机不存在或不可读（%v）：请确认文件放对了位置", keyFile, err)
		return out
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		out.Detail = fmt.Sprintf("证书与私钥不配对或已损坏（%v）：请换一对正确的文件", err)
		return out
	}
	st, err := cellgw.CertStatusFromPEM(certPEM)
	if err != nil {
		out.Detail = err.Error()
		return out
	}
	out.Fingerprint = st.Fingerprint
	out.NotAfter = st.NotAfter
	out.DaysLeft = st.DaysLeft
	if prof.Domain != "" && !cellgw.CertCoversDomain(certPEM, prof.Domain) {
		out.Detail = fmt.Sprintf("证书不包含网关域名 %s（证书签给的是 %s）：手机会校验证书，域名对不上就连不上", prof.Domain, st.DNSNames)
		return out
	}
	if st.DaysLeft < 0 {
		out.Detail = fmt.Sprintf("证书已于 %s 过期：请重新签发或更换证书文件", time.Unix(st.NotAfter, 0).Format("2006-01-02"))
		return out
	}
	out.OK = true
	out.Detail = fmt.Sprintf("证书就绪：到期 %s（剩 %d 天）", time.Unix(st.NotAfter, 0).Format("2006-01-02"), st.DaysLeft)
	return out
}

func (m *CellgwManager) precheckExit(prof cellgw.ProfileConfig) cellgwPrecheckSect {
	dial := func(target string) (bool, string) {
		conn, err := net.DialTimeout("tcp", target, 3*time.Second)
		if err != nil {
			return false, fmt.Sprintf("连不上 %s（%v）：请确认出口服务在运行、地址端口没填错", target, err)
		}
		_ = conn.Close()
		return true, fmt.Sprintf("%s 可达", target)
	}
	switch prof.ExitKind {
	case cellgw.ExitDirect, "":
		url := prof.ProbeURL
		if url == "" {
			url = "https://www.gstatic.com/generate_204"
		}
		cli := &http.Client{Timeout: 5 * time.Second}
		resp, err := cli.Get(url)
		if err != nil {
			return cellgwPrecheckSect{OK: false, Detail: fmt.Sprintf("本机直出访问探活地址 %s 失败（%v）：节点的外网出口可能不通", url, err)}
		}
		_ = resp.Body.Close()
		return cellgwPrecheckSect{OK: true, Detail: fmt.Sprintf("本机直出可达探活地址（HTTP %d）", resp.StatusCode)}
	case cellgw.ExitChain:
		if prof.ExitChainAddr == "" {
			return cellgwPrecheckSect{OK: false, Detail: "中转链的 SOCKS5 入口地址还没填"}
		}
		ok, detail := dial(prof.ExitChainAddr)
		return cellgwPrecheckSect{OK: ok, Detail: "中转链入口 " + detail}
	case cellgw.ExitSingBox, cellgw.ExitRepo:
		if prof.ExitNodeLink == "" {
			return cellgwPrecheckSect{OK: false, Detail: "出口链接还没填（落地仓库模式请先保存一次配置，让服务端把条目解析成链接）"}
		}
		raw, err := cellgw.SingBoxConfigJSON(prof.ExitNodeLink, "127.0.0.1:1080")
		if err != nil {
			return cellgwPrecheckSect{OK: false, Detail: "出口链接解析失败：" + err.Error()}
		}
		var doc struct {
			Outbounds []struct {
				Server     string `json:"server"`
				ServerPort int    `json:"server_port"`
			} `json:"outbounds"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Outbounds) == 0 || doc.Outbounds[0].Server == "" {
			return cellgwPrecheckSect{OK: false, Detail: "出口链接解析不出服务器地址"}
		}
		ob := doc.Outbounds[0]
		target := net.JoinHostPort(ob.Server, strconv.Itoa(ob.ServerPort))
		ok, detail := dial(target)
		return cellgwPrecheckSect{OK: ok, Detail: "出口服务器 " + detail}
	default:
		return cellgwPrecheckSect{OK: false, Detail: fmt.Sprintf("出口类型 %q 不认识", prof.ExitKind)}
	}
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

// localIPv4Addrs returns this machine's own IPv4 interface addresses
// (loopback excluded), sorted and deduplicated. It is the evidence
// base for the panel card's NAT-shape hint (v0.25.9): a public
// gateway IP missing from this list means the node's public address
// lives on the provider's NAT, not on any local NIC.
func localIPv4Addrs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var all []net.Addr
	for _, ifc := range ifaces {
		if ifc.Name == "lo" {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		all = append(all, addrs...)
	}
	return ipv4AddrStrings(all)
}

// ipv4AddrStrings extracts the sorted, deduplicated IPv4 strings out
// of a raw address list (pure, so tests can feed synthetic sets).
func ipv4AddrStrings(addrs []net.Addr) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() {
			continue
		}
		s := ip4.String()
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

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
	certDelivery := m.certDelivery
	precheck := m.precheck
	cfgRaw := m.cfgRaw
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
	if b, err := os.ReadFile(m.observeSincePath()); err == nil {
		if since, perr := strconv.ParseInt(string(b), 10, 64); perr == nil {
			merged["observe_since_unix"] = since
			merged["observe_auto_off_unix"] = since + int64(observeMaxDuration/time.Second)
			dirty = true
		}
	}
	m.mu.Lock()
	expired := m.observeExpired
	m.mu.Unlock()
	if expired {
		merged["observe_auto_disabled"] = true
		dirty = true
	}
	// v0.25.9: ship the evidence for the NAT-shape diagnosis in the
	// status itself — this machine's own IPv4 interface addresses
	// (loopback excluded) and the effective GatewayIP of the applied
	// config. The card shows the NIC list and, when the public gateway
	// IP is not among them, spells out that the node is 1:1 NAT and
	// the takeover matches by local address instead. Both keys are
	// additive: older panels ignore them, older agents simply never
	// send them (the card renders nothing then).
	if addrs := localIPv4Addrs(); len(addrs) > 0 {
		merged["local_addrs"] = addrs
		dirty = true
	}
	if len(cfgRaw) > 0 {
		var cfg cellgw.NodeConfig
		if err := json.Unmarshal(cfgRaw, &cfg); err == nil {
			if p, ok := cfg.Profile("default"); ok && p.GatewayIP != "" {
				merged["gateway_ip"] = p.GatewayIP
				dirty = true
			}
		}
	}
	// v0.25.12: report this machine's own UTC clock so the server can
	// measure the node's clock skew against its receive time and put
	// the number on the card (injected there as clock_skew_sec).
	// REALITY handshakes carry a timestamp and the server side
	// silently drops clients whose clock is minutes off — the
	// standing suspect for the pilot node's vless EOFs — and until
	// this field existed nothing anywhere in the chain could even
	// SEE the node's clock, let alone compare it.
	merged["agent_time_unix"] = time.Now().Unix()
	dirty = true
	if certDelivery != nil {
		merged["cert_delivery"] = certDelivery
		dirty = true
	}
	if precheck != nil {
		merged["precheck"] = precheck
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
