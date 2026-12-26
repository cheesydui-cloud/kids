package cellgw

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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
	// events is the child's recent-events ring (v0.25.10), wired by
	// the Service to the same ring the DNS/proxy side writes: the
	// fallback transition used to be a silent state flip the panel
	// could only show as "已回退", with the reason nowhere.
	events *EventLog
}

// SetEventLog wires the shared recent-events ring. Optional: without
// it the state machine behaves exactly as before, just silently.
func (m *ExitManager) SetEventLog(l *EventLog) {
	m.mu.Lock()
	m.events = l
	m.mu.Unlock()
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
	wasFellBack := m.fellBack
	m.active = m.configured
	m.fellBack = false
	m.failStreak = 0
	m.lastErr = ""
	events := m.events
	m.mu.Unlock()
	if wasFellBack {
		events.Add("出口已手动恢复为所选出口（%s）", m.configured.Kind())
	}
}

// probeURLFallback is the second, independent probe target
// (Cloudflare's connectivity-check endpoint, 204). A failure only
// counts when BOTH targets fail (v0.25.10): the primary target is a
// single third-party host (default gstatic), and a landing exit
// that blocks, hijacks or mis-resolves exactly that host used to
// latch a fallback while real traffic through the same exit flowed
// fine — a false 回退 the panel could not distinguish from a dead
// exit. A var so tests can point it at a local server.
var probeURLFallback = "https://cp.cloudflare.com/generate_204"

// ProbeOnce performs a single probe through the configured exit and
// updates the state machine. Returns the probe error (nil = healthy).
func (m *ExitManager) ProbeOnce(ctx context.Context) error {
	m.mu.RLock()
	url := m.probeURL
	m.mu.RUnlock()
	if verr := validateProbeTarget(ctx, url); verr != nil {
		// A blocked configured target is a probe failure with the
		// reason, never a dial (audit A6).
		m.mu.Lock()
		m.lastProbe = time.Now()
		m.failStreak++
		m.lastErr = verr.Error()
		m.mu.Unlock()
		return verr
	}
	err := probeThrough(ctx, m.configured, url)
	if err != nil && probeURLFallback != "" && probeURLFallback != url {
		if err2 := probeThrough(ctx, m.configured, probeURLFallback); err2 == nil {
			// The exit carried the fallback target end-to-end: the
			// exit works, only the primary target is unreachable
			// through it. Not a failure — but say so in lastErr's
			// place via the event ring is overkill; the streak reset
			// below is the whole behaviour, and State stays honest
			// (no fallback latched, no error claimed).
			err = nil
		} else {
			err = fmt.Errorf("%v（备用探活目标 %s 亦失败：%v）", err, probeURLFallback, err2)
		}
	}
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
	if threshold <= 0 {
		threshold = 3
	}
	transitioned := false
	if m.failStreak >= threshold && !m.fellBack {
		m.active = m.direct
		m.fellBack = true
		m.fellBackAt = time.Now()
		transitioned = true
	}
	streak, lastErr, url, kind := m.failStreak, m.lastErr, m.probeURL, m.configured.Kind()
	events := m.events
	m.mu.Unlock()
	if transitioned {
		events.Add("出口探活连续失败 %d 次，已回退直出（出口 %s，目标 %s）：%s", streak, kind, url, lastErr)
	}
}

// Run probes on the profile's interval until ctx ends.
func (m *ExitManager) Run(ctx context.Context, cfg ProfileConfig) {
	if cfg.ExitKind == ExitDirect {
		return // nothing to fall back from
	}
	// Probe IMMEDIATELY at start (v0.25.10): the ticker-only loop
	// left a startup blind window of interval×threshold (≈3 minutes
	// at defaults) during which a from-boot-dead exit stayed "active"
	// and every taken-over connection dialled into the void — the
	// phone fully offline while the panel still showed the selected
	// exit in use. One cycle up front shrinks the worst case to a
	// single probe timeout.
	cycle := func() {
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_ = m.ProbeOnce(pctx)
		cancel()
		m.noteFailure(cfg.ProbeFailures)
	}
	cycle()
	interval := cfg.ProbeIntervalDur()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cycle()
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
	// LastError has been in this struct since the prober existed, but
	// the card never rendered it (v0.25.10 renders it): a fallback
	// showed only "已回退", never WHY. ProbeURL names the target the
	// error belongs to.
	LastError string `json:"last_error,omitempty"`
	ProbeURL  string `json:"probe_url,omitempty"`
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
		ProbeURL:       m.probeURL,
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
// validateProbeTarget re-checks the CONFIGURED probe URL at probe
// time (audit A6): the host must not be a blocked literal or resolve
// into a blocked range, whatever the config says. The built-in
// fallback target is a fixed public URL in code and is not subject
// to config validation.
func validateProbeTarget(ctx context.Context, rawurl string) error {
	u, err := url.Parse(rawurl)
	if err != nil || u.Hostname() == "" {
		return nil // malformed URLs fail in the fetch itself, with the reason
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if IsBlockedTargetIP(ip) {
			return fmt.Errorf("probe %s: host is in a blocked range", rawurl)
		}
		return nil
	}
	if ips, lerr := net.DefaultResolver.LookupIP(ctx, "ip", host); lerr == nil {
		for _, ip := range ips {
			if IsBlockedTargetIP(ip) {
				return fmt.Errorf("probe %s: host resolves into a blocked range", rawurl)
			}
		}
	}
	return nil
}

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
