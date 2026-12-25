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
	Observed       []string         `json:"observed_segments,omitempty"`
	SingBox        string           `json:"singbox,omitempty"` // "running" / "native" / "not-installed" / "disabled"
	// SingBoxVersion is the version of the sing-box binary actually
	// in use (probed from the binary, never just the wanted version).
	SingBoxVersion string `json:"singbox_version,omitempty"`
	// ExitMode says which path the configured link exit really takes:
	// "singbox" (full protocol via sing-box) or "native" (native
	// fallback, ss/socks only). Empty for direct/chain exits.
	ExitMode string `json:"exit_mode,omitempty"`
	// ExitProtocol is the share-link scheme of the configured exit.
	ExitProtocol string `json:"exit_protocol,omitempty"`
	LastError    string `json:"last_error,omitempty"`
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

	mu     sync.Mutex
	status Status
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
		sup := &Supervisor{
			Name: "sing-box",
			Args: []string{bin, "run", "-c", cfgPath},
		}
		s.singbox = &SingBoxExit{BinaryPath: bin, ConfigPath: cfgPath, SocksAddr: socksAddr, sup: sup}
		go sup.Run(ctx)
		// Give sing-box a moment to open its SOCKS inbound.
		time.Sleep(300 * time.Millisecond)
		d, err := NewSocksDialer(ExitSingBox, socksAddr)
		rt := exitRuntime{SingBoxState: "running", Mode: "singbox", Protocol: scheme, Version: ProbeSingBoxVersion(bin)}
		return d, rt, err
	}
	return NewDirectDialer(), exitRuntime{SingBoxState: "disabled"}, nil
}

// Run starts everything and blocks until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	exit, rt, err := s.buildExit(ctx)
	if err != nil {
		return fmt.Errorf("cellgw: build exit: %w", err)
	}
	s.exitRT = rt
	s.exits = NewExitManager(exit)
	s.exits.SetProbeURL(s.profile.ProbeURL)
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
	}
	s.servers.Shutdown()
	return nil
}

// statusLoop refreshes the in-memory status and, when a status file
// path is configured via WorkDir, writes it atomically every 10s.
func (s *Service) statusLoop(ctx context.Context) {
	write := func() {
		st := s.Status()
		st.SingBox = s.exitRT.SingBoxState
		st.SingBoxVersion = s.exitRT.Version
		st.ExitMode = s.exitRT.Mode
		st.ExitProtocol = s.exitRT.Protocol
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
	}
	if !s.startedAt.IsZero() {
		st.StartedAt = s.startedAt.Unix()
	}
	if s.exits != nil {
		st.Probe = s.exits.State()
	}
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
