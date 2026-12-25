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
	SingBox        string           `json:"singbox,omitempty"` // "running" / "not-installed" / "disabled"
	LastError      string           `json:"last_error,omitempty"`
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

// buildExit constructs the configured exit dialer, starting the
// sing-box grandchild when needed. A missing sing-box binary is not
// fatal: it degrades to direct with the reason recorded in status.
func (s *Service) buildExit(ctx context.Context) (ExitDialer, string, error) {
	prof := s.profile
	switch prof.ExitKind {
	case ExitDirect:
		return NewDirectDialer(), "disabled", nil
	case ExitChain:
		d, err := NewSocksDialer(ExitChain, prof.ExitChainAddr)
		return d, "disabled", err
	case ExitSingBox:
		socksAddr := "127.0.0.1:16080"
		cfgJSON, err := SingBoxConfigJSON(prof.ExitNodeLink, socksAddr)
		if err != nil {
			return nil, "disabled", err
		}
		bin := s.cfg.SingBoxPath
		if bin == "" {
			if p, err := exec.LookPath("sing-box"); err == nil {
				bin = p
			}
		}
		if bin == "" {
			// Degrade honestly: report and run direct.
			log.Printf("cellgw: sing-box binary not found; exit falls back to direct")
			return NewDirectDialer(), "not-installed", nil
		}
		cfgPath := filepath.Join(s.cfg.WorkDir, "singbox.json")
		if err := os.MkdirAll(s.cfg.WorkDir, 0o755); err != nil {
			return nil, "disabled", err
		}
		if err := os.WriteFile(cfgPath, cfgJSON, 0o600); err != nil {
			return nil, "disabled", err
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
		return d, "running", err
	}
	return NewDirectDialer(), "disabled", nil
}

// Run starts everything and blocks until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	exit, singboxState, err := s.buildExit(ctx)
	if err != nil {
		return fmt.Errorf("cellgw: build exit: %w", err)
	}
	s.exits = NewExitManager(exit)
	s.exits.SetProbeURL(s.profile.ProbeURL)
	s.proxy = NewProxy(s.profile, s.engine, s.exits.Active)
	s.startedAt = time.Now()

	servers, err := s.engine.StartServers(s.certs.TLSConfig())
	if err != nil {
		return fmt.Errorf("cellgw: start dns: %w", err)
	}
	s.servers = servers

	errCh := make(chan error, 1)
	go func() { errCh <- s.proxy.ListenAndServe(ctx) }()
	go s.exits.Run(ctx, s.profile)
	go s.statusLoop(ctx, singboxState)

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
func (s *Service) statusLoop(ctx context.Context, singboxState string) {
	write := func() {
		st := s.Status()
		st.SingBox = singboxState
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

// ParseGatewayIP is a tiny helper for the agent: the first non-loopback
// IPv4 of a host string, or "" — used when filling GatewayIP.
func ParseGatewayIP(s string) string {
	if ip := net.ParseIP(s); ip != nil {
		return ip.To4().String()
	}
	return ""
}
