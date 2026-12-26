package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// --- v0.25.12: clock skew is measured at status-receipt time from
// the agent's own reported UTC clock and injected into the stored
// status as clock_skew_sec. Unknown (old agent) stays unknown. ----

func TestV02512InjectClockSkew(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	// Agent 300s BEHIND the server: skew = server − agent = +300.
	in := json.RawMessage(`{"running":true,"agent_time_unix":1799999700}`)
	out := injectClockSkew(in, now)
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if got, ok := doc["clock_skew_sec"].(float64); !ok || int64(got) != 300 {
		t.Fatalf("clock_skew_sec = %v, want 300", doc["clock_skew_sec"])
	}
	// Agent 90s AHEAD: negative skew, inside tolerance.
	in = json.RawMessage(`{"agent_time_unix":1800000090}`)
	out = injectClockSkew(in, now)
	doc = nil
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if got := int64(doc["clock_skew_sec"].(float64)); got != -90 {
		t.Fatalf("clock_skew_sec = %d, want -90", got)
	}
	// No agent clock field (pre-v0.25.12 agent): untouched, and no
	// fabricated zero appears.
	in = json.RawMessage(`{"running":true}`)
	if out := injectClockSkew(in, now); string(out) != string(in) {
		t.Fatalf("status without agent_time_unix must pass through untouched, got %s", out)
	}
	// Garbage in, garbage preserved (never a hard failure on the
	// status path).
	in = json.RawMessage(`not json`)
	if out := injectClockSkew(in, now); string(out) != string(in) {
		t.Fatalf("non-JSON status must pass through, got %s", out)
	}
}

func TestV02512StoredClockSkew(t *testing.T) {
	row := &db.CellgwStatusRow{Status: json.RawMessage(`{"clock_skew_sec":-450}`)}
	if v, ok := storedClockSkew(row); !ok || v != -450 {
		t.Fatalf("storedClockSkew = %d,%v; want -450,true", v, ok)
	}
	row = &db.CellgwStatusRow{Status: json.RawMessage(`{"running":true}`)}
	if _, ok := storedClockSkew(row); ok {
		t.Fatal("missing clock_skew_sec must report unknown")
	}
	if _, ok := storedClockSkew(nil); ok {
		t.Fatal("nil row must report unknown")
	}
}

// --- v0.25.12 precheck: the SSH-protection item. A set without 22
// is a LOUD warning (the operator gets locked out of the node), a
// set with 22 passes; the clock item reads the stored skew. -------

func TestV02512ProtectedPortsItem(t *testing.T) {
	prof := cellgw.DefaultProfile() // ProtectedPorts nil → {22}
	item := cellgwProtectedPortsItem(prof)
	if item.OK == nil || !*item.OK {
		t.Fatalf("default set (has 22) must pass, got %+v", item)
	}
	prof.ProtectedPorts = []int{2222} // SSH dropped from the set
	item = cellgwProtectedPortsItem(prof)
	if item.OK == nil || *item.OK {
		t.Fatalf("set without 22 must NOT pass, got %+v", item)
	}
	if !strings.Contains(item.Detail, "锁在自己机器外面") || item.Fix == "" {
		t.Fatalf("warning must spell out the lockout and the fix, got %+v", item)
	}
	prof.ProtectedPorts = []int{22, 2222}
	item = cellgwProtectedPortsItem(prof)
	if item.OK == nil || !*item.OK || !strings.Contains(item.Detail, "2222") {
		t.Fatalf("set with 22 + extras must pass and list them, got %+v", item)
	}
}

func TestV02512ClockItem(t *testing.T) {
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := &Server{DB: d}
	// No status at all → unknown, not zero, not a failure.
	item := s.cellgwClockItem(42)
	if item.OK != nil {
		t.Fatalf("no status must leave the clock item unknown, got %+v", item)
	}
	// Within tolerance.
	if err := db.UpsertCellgwStatus(d, 42, true, 0, "", json.RawMessage(`{"clock_skew_sec":45}`)); err != nil {
		t.Fatal(err)
	}
	item = s.cellgwClockItem(42)
	if item.OK == nil || !*item.OK {
		t.Fatalf("45s skew must pass, got %+v", item)
	}
	// Beyond tolerance (agent 10 minutes slow): flagged, REALITY named.
	if err := db.UpsertCellgwStatus(d, 42, true, 0, "", json.RawMessage(`{"clock_skew_sec":600}`)); err != nil {
		t.Fatal(err)
	}
	item = s.cellgwClockItem(42)
	if item.OK == nil || *item.OK {
		t.Fatalf("600s skew must be flagged, got %+v", item)
	}
	if !strings.Contains(item.Detail, "REALITY") || !strings.Contains(item.Fix, "NTP") {
		t.Fatalf("clock warning must name REALITY + the NTP fix, got %+v", item)
	}
}
