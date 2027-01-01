package server

// Segment degradation alert acceptance: a deployed segment that stays
// down for seg_alert_cycles consecutive sampling cycles raises exactly
// one webhook alert (human wording, segment named), the cooldown blocks
// repeats, recovery sends exactly one recovery alert, the feature works
// with the autoswitch master switch OFF, a fresh group-level alert
// suppresses the segment alert for the same incident, and disabling the
// feature silences it completely.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nft/internal/db"
)

type alertCapture struct {
	mu   sync.Mutex
	hits []nodeAlert
}

func (c *alertCapture) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var ev nodeAlert
	_ = json.Unmarshal(body, &ev)
	c.mu.Lock()
	c.hits = append(c.hits, ev)
	c.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (c *alertCapture) count(event string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, h := range c.hits {
		if h.Event == event {
			n++
		}
	}
	return n
}

func (c *alertCapture) texts(event string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, h := range c.hits {
		if h.Event == event {
			out = append(out, h.Text)
		}
	}
	return out
}

func TestSegDegradationAlerts(t *testing.T) {
	// Delivery mechanics go through the production send path; only the
	// transport is swapped for a plain client so the capture server on
	// loopback can receive (the guarded dial rightly refuses loopback —
	// same pattern as TestPostAlertWebhook).
	oldClient := alertHTTP
	alertHTTP = &http.Client{Timeout: nodeAlertHTTPTimeout}
	defer func() { alertHTTP = oldClient }()

	cap := &alertCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()

	rig := buildDrillRig(t, false, 0)
	if err := db.SetSetting(rig.d, "alert_webhook_url", srv.URL); err != nil {
		t.Fatal(err)
	}
	// Master switch stays OFF the whole test: alerts must still work.
	cfg := rig.s.autoswitchCfg()
	if cfg.Enabled {
		t.Fatal("master switch should be off in this test")
	}
	if !cfg.SegAlertEnabled || cfg.SegAlertCycles != 3 {
		t.Fatalf("seg alert defaults: enabled=%v cycles=%d, want true/3", cfg.SegAlertEnabled, cfg.SegAlertCycles)
	}
	cycle := func() { rig.s.aswCycle(cfg, time.Now().Unix()) }

	// Two healthy cycles establish good samples for both segments of the
	// active chain (entry→A and A→exit).
	cycle()
	cycle()

	// A goes offline: both segments grade down (endpoint down).
	rig.faA.close()
	waitOffline(t, rig.s, rig.a.ID)
	backdateLastSeen(t, rig.d, rig.a.ID)

	cycle()
	cycle()
	if n := cap.count("seg_degraded"); n != 0 {
		t.Fatalf("after 2 bad cycles: %d degraded alerts, want 0", n)
	}
	cycle()
	texts := cap.texts("seg_degraded")
	if len(texts) != 2 {
		t.Fatalf("after 3 bad cycles: %d degraded alerts, want 2 (entry→A and A→exit): %v", len(texts), texts)
	}
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, "线路变差") || !strings.Contains(joined, "持续不通") {
		t.Fatalf("alert wording off: %q", joined)
	}
	if !strings.Contains(joined, "via-a") {
		t.Fatalf("alert should name the segment's nodes: %q", joined)
	}
	// Cooldown: more bad cycles, no repeats.
	cycle()
	cycle()
	if n := cap.count("seg_degraded"); n != 2 {
		t.Fatalf("cooldown violated: %d degraded alerts, want 2", n)
	}

	// A comes back: exactly one recovery alert per segment, no new
	// degraded alerts.
	rig.faA = connectDrillAgent(t, rig.s, "ta")
	for i := 0; i < 3 && cap.count("seg_recovered") < 2; i++ {
		cycle()
	}
	if n := cap.count("seg_recovered"); n != 2 {
		t.Fatalf("recovery alerts = %d, want 2: %v", n, cap.texts("seg_recovered"))
	}
	if n := cap.count("seg_degraded"); n != 2 {
		t.Fatalf("degraded alerts after recovery = %d, want 2", n)
	}

	// A fresh group-level alert covering the same segments suppresses the
	// segment alert for the same incident.
	rt := rig.s.asw()
	rt.mu.Lock()
	rt.groupAlertAt[rig.groupID] = time.Now().Unix()
	rt.mu.Unlock()
	rig.faA.close()
	waitOffline(t, rig.s, rig.a.ID)
	backdateLastSeen(t, rig.d, rig.a.ID)
	cycle()
	cycle()
	cycle()
	if n := cap.count("seg_degraded"); n != 2 {
		t.Fatalf("group-alert suppression failed: %d degraded alerts, want 2", n)
	}
	// Once the group alert ages past the cooldown, the segment alert may
	// speak for itself.
	rt.mu.Lock()
	rt.groupAlertAt[rig.groupID] = time.Now().Unix() - int64(cfg.SegAlertCooldownS) - 10
	rt.mu.Unlock()
	cycle()
	if n := cap.count("seg_degraded"); n != 4 {
		t.Fatalf("after group alert aged out: %d degraded alerts, want 4", n)
	}

	// Feature off: total silence even while the segment stays down.
	if err := db.SetSetting(rig.d, "seg_alert_enabled", "0"); err != nil {
		t.Fatal(err)
	}
	cfg = rig.s.autoswitchCfg()
	cycle()
	cycle()
	cycle()
	if n := cap.count("seg_degraded") + cap.count("seg_recovered"); n != 6 {
		t.Fatalf("disabled feature still alerting: total %d, want 6", n)
	}
}
