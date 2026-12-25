package cellgw

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// ExitManager owns the active exit and the probe/fallback state machine
// (design §4): every ProbeInterval it fetches ProbeURL through the
// configured exit; ProbeFailures consecutive failures switch the active
// exit to direct and latch the fallback flag (the panel shows it red).
// Recovery never auto-switches back — an operator restores the exit
// manually, so a flapping node cannot oscillate the gateway.
type ExitManager struct {
	mu         sync.RWMutex
	probeURL   string
	configured ExitDialer
	active     ExitDialer
	direct     ExitDialer
	fellBack   bool
	fellBackAt time.Time
	failStreak int
	lastProbe  time.Time
	lastErr    string
}

func NewExitManager(configured ExitDialer) *ExitManager {
	d := NewDirectDialer()
	if configured == nil {
		configured = d
	}
	return &ExitManager{configured: configured, active: configured, direct: d, probeURL: probeURLDefault}
}

// SetProbeURL overrides the probe target (from the profile config).
func (m *ExitManager) SetProbeURL(u string) {
	if u == "" {
		return
	}
	m.mu.Lock()
	m.probeURL = u
	m.mu.Unlock()
}

// Active returns the dialer takeover connections should use now.
func (m *ExitManager) Active() ExitDialer {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active
}

// Restore manually switches back to the configured exit (panel action).
func (m *ExitManager) Restore() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.active = m.configured
	m.fellBack = false
	m.failStreak = 0
	m.lastErr = ""
}

// ProbeOnce performs a single probe through the configured exit and
// updates the state machine. Returns the probe error (nil = healthy).
func (m *ExitManager) ProbeOnce(ctx context.Context) error {
	m.mu.RLock()
	url := m.probeURL
	m.mu.RUnlock()
	err := probeThrough(ctx, m.configured, url)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastProbe = time.Now()
	if err == nil {
		m.failStreak = 0
		m.lastErr = ""
		return nil
	}
	m.failStreak++
	m.lastErr = err.Error()
	return err
}

// noteFailure applies the fallback threshold after a failed ProbeOnce.
func (m *ExitManager) noteFailure(threshold int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if threshold <= 0 {
		threshold = 3
	}
	if m.failStreak >= threshold && !m.fellBack {
		m.active = m.direct
		m.fellBack = true
		m.fellBackAt = time.Now()
	}
}

// Run probes on the profile's interval until ctx ends.
func (m *ExitManager) Run(ctx context.Context, cfg ProfileConfig) {
	if cfg.ExitKind == ExitDirect {
		return // nothing to fall back from
	}
	interval := cfg.ProbeIntervalDur()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_ = m.ProbeOnce(pctx)
			cancel()
			m.noteFailure(cfg.ProbeFailures)
		}
	}
}

// ProbeState is the status view of the exit state machine.
type ProbeState struct {
	ConfiguredKind string `json:"configured_kind"`
	ActiveKind     string `json:"active_kind"`
	FellBack       bool   `json:"fell_back"`
	FellBackAt     int64  `json:"fell_back_at,omitempty"` // unix seconds
	FailStreak     int    `json:"fail_streak"`
	LastProbeAt    int64  `json:"last_probe_at,omitempty"`
	LastError      string `json:"last_error,omitempty"`
}

func (m *ExitManager) State() ProbeState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := ProbeState{
		ConfiguredKind: m.configured.Kind(),
		ActiveKind:     m.active.Kind(),
		FellBack:       m.fellBack,
		FailStreak:     m.failStreak,
		LastError:      m.lastErr,
	}
	if !m.fellBackAt.IsZero() {
		st.FellBackAt = m.fellBackAt.Unix()
	}
	if !m.lastProbe.IsZero() {
		st.LastProbeAt = m.lastProbe.Unix()
	}
	return st
}

var probeURLDefault = "https://www.gstatic.com/generate_204"

// probeThrough fetches url through the exit dialer and requires a 204
// or 200. It is a real end-to-end request (design §4), not a ping.
func probeThrough(ctx context.Context, d ExitDialer, url string) error {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		},
		DisableKeepAlives: true,
	}
	client := &http.Client{Transport: tr, Timeout: 12 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("probe %s: status %d", url, resp.StatusCode)
	}
	return nil
}
