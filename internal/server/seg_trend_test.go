package server

// Trend API acceptance: seeded seg_quality_hist buckets must come back
// verbatim, with sample-weighted avg / max computed over buckets that saw
// at least one successful sample; users may only query segments deployed
// by their own rules, and the user-topology gate covers this API too.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nft/internal/db"
)

type segHistResp struct {
	Buckets []db.SegQualityHistRow `json:"buckets"`
	AvgMs   *float64               `json:"avg_ms"`
	MaxMs   *float64               `json:"max_ms"`
	Current map[string]any         `json:"current"`
}

func segHistDo(t *testing.T, s *Server, path string, cookie *http.Cookie) (*httptest.ResponseRecorder, segHistResp) {
	t.Helper()
	req := newTestRequest("GET", path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	var out segHistResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	return rec, out
}

func TestSegmentHistoryAPI(t *testing.T) {
	d := openDB(t)
	uid1, user1 := loginAsUser(t, d, 10)
	_, user2 := loginAsUser(t, d, 10)
	rig := buildDrillRigWithDB(t, d, uid1)
	admin := rig.admin
	e, a, b := rig.e, rig.a, rig.b

	now := time.Now().Unix()
	bucket := func(ageSec int64) int64 { return (now - ageSec) / 300 }
	seed := []struct {
		bk      int64
		avg     float64
		failPct float64
		samples int
	}{
		{bucket(7200), 100, 0, 10},
		{bucket(3600), 200, 0, 10},
		{bucket(1800), 300, 50, 10},
		{bucket(900), 0, 100, 5}, // fully failed: excluded from avg/max
	}
	for _, sd := range seed {
		if err := db.UpsertSegQualityHist(d, sd.bk, e.ID, a.ID, "", sd.avg, sd.failPct, sd.samples); err != nil {
			t.Fatal(err)
		}
	}

	path := fmt.Sprintf("/api/topology/segment-history?from=%d&to=%d&hours=48", e.ID, a.ID)
	rec, out := segHistDo(t, rig.s, path, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin history: %d %s", rec.Code, rec.Body.String())
	}
	if len(out.Buckets) != len(seed) {
		t.Fatalf("buckets = %d, want %d (%+v)", len(out.Buckets), len(seed), out.Buckets)
	}
	for i, sd := range seed {
		got := out.Buckets[i]
		if got.Bucket != sd.bk || got.AvgMs != sd.avg || got.FailPct != sd.failPct || got.Samples != sd.samples {
			t.Fatalf("bucket %d = %+v, want %+v", i, got, sd)
		}
	}
	// Weighted avg over the three partially/fully-ok buckets:
	// (100*10 + 200*10 + 300*10) / 30 = 200; max = 300.
	if out.AvgMs == nil || *out.AvgMs != 200 {
		t.Fatalf("avg_ms = %v, want 200", out.AvgMs)
	}
	if out.MaxMs == nil || *out.MaxMs != 300 {
		t.Fatalf("max_ms = %v, want 300", out.MaxMs)
	}

	// Owner can read it on the user route; another user cannot; a segment
	// the owner does not deploy (candidate-only via B) is refused too.
	mpath := fmt.Sprintf("/api/my/topology/segment-history?from=%d&to=%d&hours=48", e.ID, a.ID)
	if rec, _ := segHistDo(t, rig.s, mpath, user1); rec.Code != http.StatusOK {
		t.Fatalf("owner history: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := segHistDo(t, rig.s, mpath, user2); rec.Code != http.StatusForbidden {
		t.Fatalf("other user history: %d, want 403", rec.Code)
	}
	bpath := fmt.Sprintf("/api/my/topology/segment-history?from=%d&to=%d&hours=48", e.ID, b.ID)
	if rec, _ := segHistDo(t, rig.s, bpath, user1); rec.Code != http.StatusForbidden {
		t.Fatalf("candidate-only segment for owner: %d, want 403", rec.Code)
	}

	// No-history segment: 200 with empty buckets and null stats, never an
	// invented curve.
	epath := fmt.Sprintf("/api/topology/segment-history?from=%d&to=0&target=9.9.9.9:8443&hours=6", a.ID)
	rec, out = segHistDo(t, rig.s, epath, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty history: %d %s", rec.Code, rec.Body.String())
	}
	if len(out.Buckets) != 0 || out.AvgMs != nil || out.MaxMs != nil {
		t.Fatalf("empty history = %+v, want no buckets and null stats", out)
	}

	// The user-topology gate covers this API as well.
	if err := db.SetSetting(d, "user_topology_enabled", "0"); err != nil {
		t.Fatal(err)
	}
	if rec, _ := segHistDo(t, rig.s, mpath, user1); rec.Code != http.StatusForbidden {
		t.Fatalf("gated owner history: %d, want 403", rec.Code)
	}
	if rec, _ := segHistDo(t, rig.s, path, admin); rec.Code != http.StatusOK {
		t.Fatalf("gated admin history: %d, want 200", rec.Code)
	}
}
