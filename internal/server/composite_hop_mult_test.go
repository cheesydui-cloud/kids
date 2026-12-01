package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"nft/internal/db"
)

// Node billing multipliers are gone. Creating a composite still accepts the
// old field so an older client can save, and the stored multiplier stays 0.
// Per-hop traffic_multiplier input is accepted and ignored.
func TestCompositeHopMultCreateUsesOwnRateMultiplier(t *testing.T) {
	d := openDB(t)
	a, _ := db.CreateNode(d, "hop-a", "", "")
	b, _ := db.CreateNode(d, "hop-b", "", "")

	admin := loginAsAdmin(t, d)
	s := newServer(t, d)

	rec := adminJSON(t, s, admin, "POST", "/api/nodes", map[string]any{
		"name": "chain", "node_type": "composite", "rate_multiplier": 2.5,
		"hops": []map[string]any{
			{"node_id": a.ID, "mode": "userspace", "traffic_multiplier": 0.5},
			{"node_id": b.ID, "mode": "userspace"},
		},
	})
	var resp struct {
		Node struct {
			ID             int64   `json:"id"`
			RateMultiplier float64 `json:"rate_multiplier"`
		} `json:"node"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Node.RateMultiplier != 0 {
		t.Errorf("create response rate_multiplier = %v, want 0", resp.Node.RateMultiplier)
	}

	comp, err := db.GetNode(d, resp.Node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if comp.RateMultiplier != 0 {
		t.Fatalf("composite rate_multiplier want 0, got %v", comp.RateMultiplier)
	}

	hops, err := db.ListNodeHops(d, resp.Node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(hops) != 2 {
		t.Fatalf("hops = %d, want 2", len(hops))
	}
	for i, h := range hops {
		if h.TrafficMultiplier != 0 {
			t.Errorf("hop%d multiplier = %v, want 0", i, h.TrafficMultiplier)
		}
	}

	listRec := adminJSON(t, s, admin, "GET", "/api/nodes", nil)
	var listResp struct {
		Nodes []struct {
			ID             int64   `json:"id"`
			RateMultiplier float64 `json:"rate_multiplier"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range listResp.Nodes {
		if n.ID == resp.Node.ID {
			found = true
			if n.RateMultiplier != 0 {
				t.Errorf("list rate_multiplier = %v, want 0", n.RateMultiplier)
			}
		}
	}
	if !found {
		t.Fatalf("composite node %d missing from /api/nodes list", resp.Node.ID)
	}
}

// Editing a hop chain still accepts per-hop multipliers and stores nothing.
// The dedicated rate endpoint refuses the write: the multiplier lives on the user.
func TestCompositeHopMultUpdateIgnoresTrafficMultiplier(t *testing.T) {
	d := openDB(t)
	a, _ := db.CreateNode(d, "hop-a", "", "")
	b, _ := db.CreateNode(d, "hop-b", "", "")
	c, _ := db.CreateNode(d, "hop-c", "", "")

	admin := loginAsAdmin(t, d)
	s := newServer(t, d)

	createRec := adminJSON(t, s, admin, "POST", "/api/nodes", map[string]any{
		"name": "chain", "node_type": "composite", "rate_multiplier": 4.0,
		"hops": []map[string]any{
			{"node_id": a.ID, "mode": "userspace"},
			{"node_id": b.ID, "mode": "userspace"},
		},
	})
	var createResp struct {
		Node struct {
			ID int64 `json:"id"`
		} `json:"node"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatal(err)
	}
	compID := createResp.Node.ID

	adminJSON(t, s, admin, "POST", "/api/nodes/"+itoa(compID)+"/hops", map[string]any{
		"hops": []map[string]any{
			{"node_id": a.ID, "mode": "userspace", "traffic_multiplier": 9.0},
			{"node_id": b.ID, "mode": "kernel", "traffic_multiplier": 8.0},
			{"node_id": c.ID, "mode": "userspace", "traffic_multiplier": 7.0},
		},
	})

	hops, err := db.ListNodeHops(d, compID)
	if err != nil {
		t.Fatal(err)
	}
	if len(hops) != 3 {
		t.Fatalf("hops = %d, want 3", len(hops))
	}
	for i, h := range hops {
		if h.TrafficMultiplier != 0 {
			t.Errorf("hop%d multiplier = %v, want 0", i, h.TrafficMultiplier)
		}
	}

	body, _ := json.Marshal(map[string]any{"rate_multiplier": 6.5})
	req := newTestRequest("POST", "/api/nodes/"+itoa(compID)+"/rate-multiplier", bytes.NewReader(body))
	req.AddCookie(admin)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rate-multiplier status = %d body=%s", rec.Code, rec.Body.String())
	}
	comp, err := db.GetNode(d, compID)
	if err != nil {
		t.Fatal(err)
	}
	if comp.RateMultiplier != 0 {
		t.Fatalf("composite rate_multiplier = %v, want 0", comp.RateMultiplier)
	}
}
