package cellgw

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Status is the child's self-report. The agent reads it (file or WS
// relay) and forwards it to the panel; every field is display data.
type Status struct {
	Running        bool             `json:"running"`
	Profile        string           `json:"profile"`
	Domain         string           `json:"domain,omitempty"`
	StartedAt      int64            `json:"started_at,omitempty"`
	RulesetVersion string           `json:"ruleset_version,omitempty"`
	Cert           CertStatus       `json:"cert"`
	Probe          ProbeState       `json:"probe"`
	Counters       CountersSnapshot `json:"counters"`
	// Events is the child's recent-events ring (v0.25.10): the last
	// 10 refusals / dial failures / probe fallbacks with timestamps,
	// so the panel shows WHERE connections died instead of a bare 0.
	Events   []Event  `json:"events,omitempty"`
	Observed []string `json:"observed_segments,omitempty"`
	SingBox  string   `json:"singbox,omitempty"` // "running" / "native" / "not-installed" / "disabled"
	// SingBoxVersion is the version of the sing-box binary actually
	// in use (probed from the binary, never just the wanted version).
	SingBoxVersion string `json:"singbox_version,omitempty"`
	// ExitMode says which path the configured link exit really takes:
	// "singbox" (full protocol via sing-box) or "native" (native
	// fallback, ss/socks only). Empty for direct/chain exits.
	ExitMode string `json:"exit_mode,omitempty"`
	// ExitProtocol is the share-link scheme of the configured exit.
	ExitProtocol string `json:"exit_protocol,omitempty"`
	// Sing-box liveness (v0.25.10): until these existed, the SingBox
	// state above was written once at startup and never re-checked —
	// a sing-box that crashed on its config showed "running" forever
	// while its SOCKS port had no listener, and the panel could only
	// show the probe's fallback, never the cause. These are sampled
	// from the supervisor on every status write.
	SingBoxRunning  bool   `json:"singbox_running,omitempty"`
	SingBoxRestarts int    `json:"singbox_restarts,omitempty"`
	SingBoxError    string `json:"singbox_error,omitempty"`
	// SingBoxLogTail is sing-box's own recent output (v0.25.11,
	// last ~30 lines, oldest first), sampled on every status write.
	// It runs parallel to Events: Events holds the gateway's own
	// narration of failures, this holds the child's own words —
	// a failed vless dial's real reason (unreachable landing,
	// REALITY rejection, timeout) exists only in the latter.
	SingBoxLogTail []string `json:"singbox_log_tail,omitempty"`
	// SingBoxLastExitTail is the preserved ending of the most recent
	// sing-box exit (v0.25.12): the lines the process printed right
	// before it died, snapshotted at exit time. The live tail above
	// refills with the restarted process's output within seconds on
	// a probed node, so without this slot the exit's own explanation
	// was never visible on the panel.
	SingBoxLastExitTail []string `json:"singbox_last_exit_tail,omitempty"`
	LastError           string   `json:"last_error,omitempty"`
}

// Service is one cellgw child process: DNS servers + takeover proxy +
// exit probing (+ the sing-box grandchild when configured). It serves
// exactly one profile (phase 1: "default").
type Service struct {
	cfg     NodeConfig
	profile ProfileConfig
	sets    RuleSets

	engine    *Engine
	certs     *CertStore
	exits     *ExitManager
	proxy     *Proxy
	servers   *Servers
	singbox   *SingBoxExit
	exitRT    exitRuntime
	startedAt time.Time

	mu           sync.Mutex
	status       Status
	lastRunError string // most recent Run() failure, verbatim (v0.25.14)
}

// NewService builds a service from the node config's default profile.
func NewService(cfg NodeConfig) (*Service, error) {
	prof, ok := cfg.Profile("default")
	if !ok {
		if len(cfg.Profiles) == 1 {
			prof = cfg.Profiles[0]
		} else {
			return nil, fmt.Errorf("cellgw: no \"default\" profile in config")
		}
	}
	prof.withDefaults()
	if err := prof.Validate(); err != nil {
		return nil, err
	}
	sets := LoadRuleSets(cfg.WorkDir)
	if cfg.RulesetVersion != "" {
		sets.Version = cfg.RulesetVersion
	}
	s := &Service{cfg: cfg, profile: prof, sets: sets}
	s.certs = NewCertStore(prof.CertFile, prof.KeyFile)
	s.engine = NewEngine(prof, sets, nil, nil)
	return s, nil
}

// exitRuntime describes how the configured exit is really served,
// for the status report. SingBoxState keeps the historic values and
// adds "native" for the native fallback mode.
type exitRuntime struct {
	SingBoxState string
	Mode         string // "singbox" | "native" | ""
	Protocol     string
	Version      string
}

// resolveSingBoxBinary finds a usable sing-box binary: the configured
// path (the daemon's distributor fills it with the managed binary)
// wins, then PATH. A configured path that does not exist counts as
// missing — never as a reason to pretend.
func (s *Service) resolveSingBoxBinary() string {
	if s.cfg.SingBoxPath != "" {
		if _, err := os.Stat(s.cfg.SingBoxPath); err == nil {
			return s.cfg.SingBoxPath
		}
		return ""
	}
	if p, err := exec.LookPath("sing-box"); err == nil {
		return p
	}
	return ""
}

// buildExit constructs the configured exit dialer. Link exits prefer
// the sing-box path (full protocol). With no sing-box binary on the
// node they fall back to the native dialer (ss/socks only); a link
// whose protocol needs sing-box then refuses to start with the gap
// spelled out — v0.25.0 silently degraded such exits to direct,
// which sent "proxied" traffic out unproxied.
func (s *Service) buildExit(ctx context.Context) (ExitDialer, exitRuntime, error) {
	prof := s.profile
	switch prof.ExitKind {
	case ExitDirect:
		return NewDirectDialer(), exitRuntime{SingBoxState: "disabled"}, nil
	case ExitChain:
		d, err := NewSocksDialer(ExitChain, prof.ExitChainAddr)
		return d, exitRuntime{SingBoxState: "disabled"}, err
	case ExitSingBox:
		scheme := linkScheme(prof.ExitNodeLink)
		// Audit A5: the exit server is validated here, in the child,
		// so panel-saved and hand-written configs are held to the
		// same rule. The chain kind is exempt by design (its entry
		// may be this node's own loopback chain address).
		if srv, serr := exitServerHost(prof.ExitNodeLink); serr != nil {
			return nil, exitRuntime{SingBoxState: "disabled", Protocol: scheme}, serr
		} else if gerr := guardExitServer(srv); gerr != nil {
			return nil, exitRuntime{SingBoxState: "disabled", Protocol: scheme}, gerr
		}
		bin := s.resolveSingBoxBinary()
		if bin == "" {
			d, nerr := NativeDialerForLink(prof.ExitNodeLink)
			if nerr == nil {
				log.Printf("cellgw: no sing-box binary; exit runs in native fallback mode (ss/socks only)")
				return d, exitRuntime{SingBoxState: "native", Mode: "native", Protocol: scheme}, nil
			}
			return nil, exitRuntime{SingBoxState: "not-installed", Protocol: scheme},
				fmt.Errorf("cellgw: exit protocol %q needs sing-box, but no sing-box binary is available on this node (distribution failed or not installed): %v", scheme, nerr)
		}
		socksAddr := "127.0.0.1:16080"
		cfgJSON, err := SingBoxConfigJSON(prof.ExitNodeLink, socksAddr)
		if err != nil {
			return nil, exitRuntime{SingBoxState: "disabled", Protocol: scheme}, err
		}
		cfgPath := filepath.Join(s.cfg.WorkDir, "singbox.json")
		if err := os.MkdirAll(s.cfg.WorkDir, 0o755); err != nil {
			return nil, exitRuntime{SingBoxState: "disabled", Protocol: scheme}, err
		}
		if err := os.WriteFile(cfgPath, cfgJSON, 0o600); err != nil {
			return nil, exitRuntime{SingBoxState: "disabled", Protocol: scheme}, err
		}
		// Validate the generated config with sing-box ITSELF before
		// supervising it (v0.25.10): a config the binary rejects used
		// to surface only as an invisible crash loop behind a status
		// that said "running". Failing here makes buildExit return
		// the binary's own complaint, which the panel shows as the
		// child's start error — the reason, not just the symptom.
		if out, err := exec.Command(bin, "check", "-c", cfgPath).CombinedOutput(); err != nil {
			return nil, exitRuntime{SingBoxState: "disabled", Protocol: scheme},
				fmt.Errorf("cellgw: sing-box rejected the generated config: %v: %s", err, strings.TrimSpace(string(out)))
		}
		// Take over the SOCKS port before supervising a new sing-box
		// (v0.25.13): a previous generation's sing-box survives its
		// parent's SIGKILL as an orphan and keeps holding 16080, and
		// every new sing-box then FATALs on the bind and crash-loops
		// (the pilot node's version-switch lockup). buildExit is the
		// one path every child start flows through — first start,
		// config save, version switch, panel re-enable — so claiming
		// here makes the takeover automatic, no operator action on
		// the node. A port held by a NON-sing-box process fails the
		// start with the reason, rather than killing a stranger.
		if err := claimSingBoxSocks(bin, cfgPath, socksAddr, singBoxClaimTimeout); err != nil {
			return nil, exitRuntime{SingBoxState: "disabled", Protocol: scheme},
				fmt.Errorf("cellgw: sing-box 的 SOCKS 端口接管失败: %w", err)
		}
		sup := &Supervisor{
			Name: "sing-box",
			Args: []string{bin, "run", "-c", cfgPath},
		}
		s.singbox = &SingBoxExit{BinaryPath: bin, ConfigPath: cfgPath, SocksAddr: socksAddr, sup: sup}
		go sup.Run(ctx)
		// Wait until the SOCKS inbound actually accepts (v0.25.10:
		// was a blind 300ms sleep — on a slow node the first takeover
		// connections and probes ate ECONNREFUSED for no reason).
		// Giving up waiting is not fatal: the prober judges the exit
		// and the supervisor state in the status shows the crash loop
		// if there is one.
		s.waitSingBoxReady(socksAddr, 5*time.Second)
		d, err := NewSocksDialer(ExitSingBox, socksAddr)
		rt := exitRuntime{SingBoxState: "running", Mode: "singbox", Protocol: scheme, Version: ProbeSingBoxVersion(bin)}
		return d, rt, err
	}
	return NewDirectDialer(), exitRuntime{SingBoxState: "disabled"}, nil
}

// Run starts everything and blocks until ctx is cancelled.
//
// Before anything is built, the child claims its own listener
// ports (v0.25.14): a stale child of this same gateway, orphaned
// when its daemon was replaced by an agent upgrade/restart, would
// otherwise hold :853 / the takeover port forever and every new
// child would die in StartServers with a bind error, restart-
// looping on a bare "exit status 2" (see child_guard.go). Any
// error Run returns is also recorded verbatim for the status
// report (Status.LastError) and, by RunChild, into the status
// file — the panel shows the child's own words, not just its
// exit code.
func (s *Service) Run(ctx context.Context) error {
	if err := s.claimListenerPorts(); err != nil {
		err = fmt.Errorf("cellgw: claim listener ports: %w", err)
		s.setRunError(err)
		return err
	}
	err := s.run(ctx)
	if err != nil {
		s.setRunError(err)
	}
	return err
}

// setRunError records the Run failure for Status().
func (s *Service) setRunError(err error) {
	s.mu.Lock()
	s.lastRunError = err.Error()
	s.mu.Unlock()
}

func (s *Service) run(ctx context.Context) error {
	exit, rt, err := s.buildExit(ctx)
	if err != nil {
		return fmt.Errorf("cellgw: build exit: %w", err)
	}
	s.exitRT = rt
	s.exits = NewExitManager(exit)
	s.exits.SetProbeURL(s.profile.ProbeURL)
	s.exits.SetEventLog(s.engine.Events())
	s.proxy = NewProxy(s.profile, s.engine, s.exits.Active)
	s.startedAt = time.Now()

	servers, err := s.engine.StartServers(s.certs.DoTTLSConfig())
	if err != nil {
		return fmt.Errorf("cellgw: start dns: %w", err)
	}
	s.servers = servers

	errCh := make(chan error, 1)
	go func() { errCh <- s.proxy.ListenAndServe(ctx) }()
	go s.exits.Run(ctx, s.profile)
	go s.statusLoop(ctx)
	go s.watchRestoreRequests(ctx)

	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("cellgw: takeover: %w", err)
		}
	case err := <-servers.Errors():
		// A DNS serve goroutine died after binding (audit D2).
		// Report the whole service as failed so the supervisor
		// restarts it and the status stops claiming "running".
		if err != nil {
			return fmt.Errorf("cellgw: dns serve: %w", err)
		}
		return fmt.Errorf("cellgw: dns serve exited unexpectedly")
	}
	s.servers.Shutdown()
	return nil
}

// waitSingBoxReady polls the sing-box SOCKS inbound until it
// accepts a connection or the budget runs out. A bare connect+close
// is harmless to a SOCKS server (it just sees an aborted handshake).
// It also stops early when the supervisor reports the child already
// exited — waiting out the budget for a dead process helps no one.
func (s *Service) waitSingBoxReady(socksAddr string, budget time.Duration) {
	deadline := time.Now().Add(budget)
	for {
		conn, err := net.DialTimeout("tcp", socksAddr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		if s.singbox != nil && s.singbox.sup != nil && !s.singbox.sup.Running() && s.singbox.sup.LastExit() != "" {
			return // child already exited once; the crash loop is the status's story to tell
		}
		if time.Now().After(deadline) {
			log.Printf("cellgw: sing-box SOCKS %s not accepting after %v (supervisor state will show why)", socksAddr, budget)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// statusLoop refreshes the in-memory status and, when a status file
// path is configured via WorkDir, writes it atomically every 10s.
func (s *Service) statusLoop(ctx context.Context) {
	prevSingBoxRestarts := 0
	write := func() {
		// Sing-box liveness first (v0.25.10): the restart event must
		// enter the ring BEFORE Status() snapshots it, or the event
		// lags a full status cycle behind the counters it explains.
		var sbRunning bool
		var sbRestarts int
		var sbError string
		if s.singbox != nil {
			running, restarts, lastExit := s.singbox.Liveness()
			sbRunning, sbRestarts = running, restarts
			if restarts > 0 || !running {
				sbError = lastExit
			}
			if restarts > prevSingBoxRestarts {
				s.engine.Events().Add("sing-box 子进程退出后重启（累计 %d 次）：%s", restarts, lastExit)
			}
			prevSingBoxRestarts = restarts
		}
		st := s.Status()
		st.SingBox = s.exitRT.SingBoxState
		st.SingBoxVersion = s.exitRT.Version
		st.ExitMode = s.exitRT.Mode
		st.ExitProtocol = s.exitRT.Protocol
		if s.singbox != nil {
			st.SingBoxRunning = sbRunning
			st.SingBoxRestarts = sbRestarts
			st.SingBoxError = sbError
			st.SingBoxLogTail = s.singbox.LogTail()
			st.SingBoxLastExitTail = s.singbox.LastExitTail()
		}
		s.mu.Lock()
		s.status = st
		s.mu.Unlock()
		if s.cfg.WorkDir != "" {
			b, err := json.Marshal(st)
			if err == nil {
				tmp := filepath.Join(s.cfg.WorkDir, "status.json.tmp")
				if os.WriteFile(tmp, b, 0o644) == nil {
					_ = os.Rename(tmp, filepath.Join(s.cfg.WorkDir, "status.json"))
				}
			}
		}
	}
	write()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			write()
			return
		case <-t.C:
			write()
		}
	}
}

// Status snapshots the service state.
func (s *Service) Status() Status {
	st := Status{
		Running:        !s.startedAt.IsZero(),
		Profile:        s.profile.Name,
		Domain:         s.profile.Domain,
		RulesetVersion: s.sets.Version,
		Cert:           s.certs.Status(),
		Counters:       s.engine.Counters.Snapshot(),
		Observed:       s.engine.ObservedSegments(),
		Events:         s.engine.Events().Snapshot(),
	}
	if !s.startedAt.IsZero() {
		st.StartedAt = s.startedAt.Unix()
	}
	if s.exits != nil {
		st.Probe = s.exits.State()
	}
	s.mu.Lock()
	st.LastError = s.lastRunError
	s.mu.Unlock()
	return st
}

// RestoreExit is the panel's manual "switch back to configured exit"
// action (design §4: no automatic switch-back).
func (s *Service) RestoreExit() {
	if s.exits != nil {
		s.exits.Restore()
	}
}

// RestoreRequestFile is the name of the control file the agent drops
// into the child's WorkDir to ask for an exit restore. The child is a
// separate process with no control channel of its own; a file drop is
// the simplest reliable signal (audit M4: RestoreExit used to be dead
// code — no frame, no API, no path from the panel to this process).
const RestoreRequestFile = "restore.request"

// RestoreRequestPath is where the agent writes the restore request
// for a child rooted at workDir.
func RestoreRequestPath(workDir string) string {
	return filepath.Join(workDir, RestoreRequestFile)
}

// RequestRestore asks a running child rooted at workDir to switch back
// to its configured exit. Writing the file is the whole protocol; the
// child polls for it, consumes it, and restores. Safe to call when no
// child is running — the request is then consumed (as a no-op) by the
// next child that starts with this WorkDir.
func RequestRestore(workDir string) error {
	if workDir == "" {
		return fmt.Errorf("cellgw: restore request needs a work dir")
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return err
	}
	tmp := RestoreRequestPath(workDir) + ".tmp"
	if err := os.WriteFile(tmp, []byte("restore\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, RestoreRequestPath(workDir))
}

// watchRestoreRequests polls for the restore control file and applies
// it. One-second polling of a single stat is cheap and keeps the
// worst-case panel-to-gateway latency at ~1s.
func (s *Service) watchRestoreRequests(ctx context.Context) {
	if s.cfg.WorkDir == "" {
		return
	}
	path := RestoreRequestPath(s.cfg.WorkDir)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := os.Stat(path); err == nil {
				_ = os.Remove(path)
				log.Printf("cellgw: exit restore requested via control file; switching back to configured exit")
				s.RestoreExit()
			}
		}
	}
}

// LookupIPFunc resolves a hostname to IPs; a package variable so tests
// can stub DNS (production code paths must never depend on real DNS
// being reachable from a unit test).
var LookupIPFunc = net.LookupIP

// ParseGatewayIP resolves a host string to the IPv4 the gateway should
// answer with: the string itself when it already is an IPv4 literal,
// otherwise the first non-loopback IPv4 from resolving it as a DNS
// name. "" when neither works. Used when filling GatewayIP from a
// node's relay host, which by design may be a stable domain (the
// panel's "auto" value) rather than an IP — stuffing the domain itself
// into GatewayIP is exactly the v0.25.2 bug this replaces.
func ParseGatewayIP(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if ip := net.ParseIP(s); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String()
		}
		return ""
	}
	ips, err := LookupIPFunc(s)
	if err != nil {
		return ""
	}
	for _, ip := range ips {
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() {
			continue
		}
		return v4.String()
	}
	return ""
}
