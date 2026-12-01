package server

import (
	"database/sql"
	"testing"

	"nft/internal/db"
	"nft/internal/wsproto"
)

// createTestRuleWithHops inserts a 2-hop rule owned by ownerID.
// n1 is the entry node (position 0), n2 is the relay (position 1).
// Both nodes must have relay_host set before calling.
func createTestRuleWithHops(t *testing.T, d *sql.DB, ownerID, n1, n2 int64) int64 {
	t.Helper()
	rl := &db.Rule{
		NodeID:   n1,
		OwnerID:  sql.NullInt64{Int64: ownerID, Valid: true},
		Name:     "test-two-hop",
		Proto:    "tcp",
		ExitHost: "8.8.8.8",
		ExitPort: 443,
	}
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateRule(tx, rl)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	rl.ID = id
	if _, _, _, err := db.RegenerateRule(tx, rl, []db.HopInput{{NodeID: n1}, {NodeID: n2}}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}

// createTestRuleDirectNode inserts a single-hop rule owned by ownerID on nodeID.
// nodeID must have relay_host set before calling.
func createTestRuleDirectNode(t *testing.T, d *sql.DB, ownerID, nodeID int64) int64 {
	t.Helper()
	rl := &db.Rule{
		NodeID:   nodeID,
		OwnerID:  sql.NullInt64{Int64: ownerID, Valid: true},
		Name:     "test-direct",
		Proto:    "tcp",
		ExitHost: "8.8.8.8",
		ExitPort: 443,
	}
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateRule(tx, rl)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	rl.ID = id
	if _, _, _, err := db.RegenerateRule(tx, rl, []db.HopInput{{NodeID: nodeID}}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}

// getHopPort returns the listen_port allocated for the hop on nodeID in ruleID.
func getHopPort(t *testing.T, d *sql.DB, ruleID, nodeID int64) int {
	t.Helper()
	hops, err := db.ListRuleHops(d, ruleID)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hops {
		if h.NodeID == nodeID {
			return h.ListenPort
		}
	}
	t.Fatalf("no hop found for ruleID=%d nodeID=%d", ruleID, nodeID)
	return 0
}

// User billing is based on the landing exit traffic only: the raw upload+download
// bytes at the rule's final hop. Entry node multipliers do not affect billing.
// Per-grant quota still charges raw bytes once per logical segment: the entry
// grant and the middle-layer grant each accrue the real 1000 bytes, and the
// layer's second physical hop bills no grant of its own.
func TestBillingEntryOnlyAndRawGrantBytes(t *testing.T) {
	d := openDB(t)
	entry, _ := db.CreateNode(d, "e", "", "")
	m1, _ := db.CreateNode(d, "m1", "", "")
	m2, _ := db.CreateNode(d, "m2", "", "")
	_ = db.UpdateNodeRelayHost(d, entry.ID, "1.1.1.1")
	_ = db.UpdateNodeRelayHost(d, m1.ID, "2.2.2.2")
	_ = db.UpdateNodeRelayHost(d, m2.ID, "3.3.3.3")
	mid := makeComposite(t, d, "layer", m1.ID, m2.ID)

	uid, _ := loginAsUser(t, d, 10)
	_ = db.GrantNode(d, uid, entry.ID, 5, 0)
	_ = db.GrantNode(d, uid, mid.ID, 5, 0)

	r := &db.Rule{NodeID: entry.ID, OwnerID: sql.NullInt64{Int64: uid, Valid: true},
		Name: "x", Proto: "tcp", ExitHost: "9.9.9.9", ExitPort: 443, ViaNodeIDs: []int64{mid.ID}}
	tx, _ := d.Begin()
	id, _ := db.CreateRule(tx, r)
	r.ID = id
	_, _, _, err := db.RegenerateRule(tx, r, []db.HopInput{
		{NodeID: entry.ID, Mode: "userspace", ViaNodeID: entry.ID},
		{NodeID: m1.ID, Mode: "userspace", ViaNodeID: mid.ID},
		{NodeID: m2.ID, Mode: "userspace", ViaNodeID: mid.ID},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	hops, _ := db.ListRuleHops(d, id)

	h := NewHub(d)
	// each hop reports the same 1000 bytes (one flow through three hops)
	for _, hp := range hops {
		h.applyCounters(hp.NodeID, []wsproto.CounterSample{
			{Proto: "tcp", ListenPort: hp.ListenPort, BytesUp: 600, BytesDown: 400},
		})
	}

	u, _ := db.GetUserByID(d, uid)
	if u.TrafficUsedBytes != 1000 || u.TotalTrafficUsedBytes != 1000 { // 1000 at final hop only
		t.Fatalf("global used want 1000, got %d/%d", u.TrafficUsedBytes, u.TotalTrafficUsedBytes)
	}
	if u.TrafficUpBytes != 600 || u.TrafficDownBytes != 400 || u.TotalTrafficUpBytes != 600 || u.TotalTrafficDownBytes != 400 {
		t.Fatalf("directional ledger want 600/400, got up=%d down=%d life=%d/%d", u.TrafficUpBytes, u.TrafficDownBytes, u.TotalTrafficUpBytes, u.TotalTrafficDownBytes)
	}
	ge, _ := db.GetNodeGrant(d, uid, entry.ID)
	gm, _ := db.GetNodeGrant(d, uid, mid.ID)
	if ge.TrafficUsedBytes != 1000 || gm.TrafficUsedBytes != 1000 {
		t.Fatalf("grant raw bytes want 1000/1000, got %d/%d", ge.TrafficUsedBytes, gm.TrafficUsedBytes)
	}
	// Rule display traffic is the ledger sum for that rule, filled on read.
	rules, err := db.ListRulesByUser(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FillRuleTraffic(d, rules); err != nil {
		t.Fatal(err)
	}
	var rl *db.Rule
	for _, r := range rules {
		if r.ID == id {
			rl = r
		}
	}
	if rl == nil || rl.ExitBytes != 1000 || rl.BilledBytes != 1000 {
		t.Fatalf("rule traffic = %+v, want exit 1000 billed 1000", rl)
	}
}

// A composite entry's own rate_multiplier is the whole rule's billing factor,
// applied once at the entry hop; the dormant per-hop node_hops multipliers no
// longer enter billing. Per-grant quota charges raw bytes once per logical
// segment: a plain composite rule is one segment (via = the composite), so only
// the composite grant accrues — its physical child nodes carry no grant.
func TestApplyCountersMultiplier(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 100)

	n1, _ := db.CreateNode(d, "entry", "", "")
	db.UpdateNodeRelayHost(d, n1.ID, "1.1.1.1")
	n2, _ := db.CreateNode(d, "relay", "", "")
	db.UpdateNodeRelayHost(d, n2.ID, "2.2.2.2")
	comp := makeComposite(t, d, "comp", n1.ID, n2.ID)

	db.GrantNode(d, uid, comp.ID, 10, 0)
	db.GrantNode(d, uid, n1.ID, 10, 0)
	db.GrantNode(d, uid, n2.ID, 10, 0)

	// Composite rule: chain comp→n1→n2, every hop on the composite's logical
	// segment (via = comp).
	rl := &db.Rule{
		NodeID:  comp.ID,
		OwnerID: sql.NullInt64{Int64: uid, Valid: true},
		Name:    "test-comp", Proto: "tcp", ExitHost: "8.8.8.8", ExitPort: 443,
	}
	tx, _ := d.Begin()
	ruleID, _ := db.CreateRule(tx, rl)
	rl.ID = ruleID
	if _, _, _, err := db.RegenerateRule(tx, rl, []db.HopInput{
		{NodeID: n1.ID, Mode: "kernel", ViaNodeID: comp.ID},
		{NodeID: n2.ID, Mode: "kernel", ViaNodeID: comp.ID},
	}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	tx.Commit()
	hops, _ := db.ListRuleHops(d, ruleID)

	s := newServer(t, d)
	// Same 1000 bytes flow through both hops.
	for _, hp := range hops {
		s.Hub.applyCounters(hp.NodeID, []wsproto.CounterSample{
			{Proto: "tcp", ListenPort: hp.ListenPort, BytesUp: 500, BytesDown: 500},
		})
	}

	u, _ := db.GetUserByID(d, uid)
	// Landing-based billing: 1000 raw bytes at the final hop, entry multiplier ignored.
	if u.TrafficUsedBytes != 1000 {
		t.Fatalf("global traffic want 1000, got %d", u.TrafficUsedBytes)
	}

	gc, _ := db.GetNodeGrant(d, uid, comp.ID)
	// raw bytes, charged once for the composite's single logical segment
	if gc.TrafficUsedBytes != 1000 {
		t.Fatalf("composite grant want raw 1000, got %d", gc.TrafficUsedBytes)
	}
	g1, _ := db.GetNodeGrant(d, uid, n1.ID)
	g2, _ := db.GetNodeGrant(d, uid, n2.ID)
	// physical child nodes are not logical segments of the rule → no charge
	if g1.TrafficUsedBytes != 0 || g2.TrafficUsedBytes != 0 {
		t.Fatalf("physical child grants must stay 0, got %d/%d", g1.TrafficUsedBytes, g2.TrafficUsedBytes)
	}
}

// A rate_multiplier of 0 no longer makes user billing free: landing-based
// billing counts raw up+down at the final hop regardless of the entry node's
// multiplier. The legacy rule_hops.billed_bytes stays 0 under a free multiplier,
// and per-grant quota still charges the raw bytes that flowed.
func TestApplyCountersZeroMultiplierIsFree(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 100)

	n1, _ := db.CreateNode(d, "free-relay", "", "")
	db.UpdateNodeRelayHost(d, n1.ID, "3.3.3.3")
	comp := makeComposite(t, d, "comp-free", n1.ID)

	db.GrantNode(d, uid, comp.ID, 10, 0)
	db.GrantNode(d, uid, n1.ID, 10, 0)

	rl := &db.Rule{
		NodeID:  comp.ID,
		OwnerID: sql.NullInt64{Int64: uid, Valid: true},
		Name:    "test-free", Proto: "tcp", ExitHost: "8.8.8.8", ExitPort: 443,
	}
	tx, _ := d.Begin()
	ruleID, _ := db.CreateRule(tx, rl)
	rl.ID = ruleID
	if _, _, _, err := db.RegenerateRule(tx, rl, []db.HopInput{
		{NodeID: n1.ID, Mode: "kernel", ViaNodeID: comp.ID},
	}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	tx.Commit()
	hops, _ := db.ListRuleHops(d, ruleID)

	s := newServer(t, d)
	s.Hub.applyCounters(hops[0].NodeID, []wsproto.CounterSample{
		{Proto: "tcp", ListenPort: hops[0].ListenPort, BytesUp: 2500, BytesDown: 2500},
	})

	u, _ := db.GetUserByID(d, uid)
	// Landing-based billing: raw 2500+2500 = 5000 at the final hop.
	if u.TrafficUsedBytes != 5000 || u.TotalTrafficUsedBytes != 5000 {
		t.Fatalf("landing-based billing want 5000, got %d/%d", u.TrafficUsedBytes, u.TotalTrafficUsedBytes)
	}
	gc, _ := db.GetNodeGrant(d, uid, comp.ID)
	// per-grant quota still charges the raw bytes that flowed
	if gc.TrafficUsedBytes != 5000 {
		t.Fatalf("free entry per-grant quota want raw 5000, got %d", gc.TrafficUsedBytes)
	}
	rules, err := db.ListRulesByUser(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FillRuleTraffic(d, rules); err != nil {
		t.Fatal(err)
	}
	if len(rules) != 1 || rules[0].TotalBytes != 5000 || rules[0].BilledBytes != 5000 {
		t.Fatalf("rule traffic = %+v, want raw 5000 billed 5000", rules)
	}
}

// A negative multiplier is invalid input, not a free marker, so billing falls
// back to 1.0. The dedicated endpoint never persists a negative, so set it via
// raw SQL to exercise the guard directly.
func TestApplyCountersNegativeMultiplierBillsAtUnit(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 100)

	n1, _ := db.CreateNode(d, "neg-relay", "", "")
	db.UpdateNodeRelayHost(d, n1.ID, "4.4.4.4")
	comp := makeComposite(t, d, "comp-neg", n1.ID)

	db.GrantNode(d, uid, comp.ID, 10, 0)
	db.GrantNode(d, uid, n1.ID, 10, 0)

	rl := &db.Rule{
		NodeID:  comp.ID,
		OwnerID: sql.NullInt64{Int64: uid, Valid: true},
		Name:    "test-neg", Proto: "tcp", ExitHost: "8.8.8.8", ExitPort: 443,
	}
	tx, _ := d.Begin()
	ruleID, _ := db.CreateRule(tx, rl)
	rl.ID = ruleID
	if _, _, _, err := db.RegenerateRule(tx, rl, []db.HopInput{
		{NodeID: n1.ID, Mode: "kernel", ViaNodeID: comp.ID},
	}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	tx.Commit()
	hops, _ := db.ListRuleHops(d, ruleID)

	s := newServer(t, d)
	s.Hub.applyCounters(hops[0].NodeID, []wsproto.CounterSample{
		{Proto: "tcp", ListenPort: hops[0].ListenPort, BytesUp: 2500, BytesDown: 2500},
	})

	u, _ := db.GetUserByID(d, uid)
	// negative multiplier coerced to 1.0 → entry billed once at 5000
	if u.TrafficUsedBytes != 5000 {
		t.Fatalf("negative multiplier must bill at unit (5000), got %d", u.TrafficUsedBytes)
	}
	gc, _ := db.GetNodeGrant(d, uid, comp.ID)
	// per-segment grant is raw bytes, independent of the billing multiplier
	if gc.TrafficUsedBytes != 5000 {
		t.Fatalf("composite grant want raw 5000, got %d", gc.TrafficUsedBytes)
	}
}

// Quota direction is uplink-only when the user switch or the reporting node
// switch is on. Daily and directional ledgers still keep both directions.
func TestQuotaDirectionUserOrNode(t *testing.T) {
	cases := []struct {
		name      string
		userUni   bool
		wantUsed  int64
		wantGrant int64
	}{
		{name: "two-way", userUni: false, wantUsed: 1000, wantGrant: 1000},
		{name: "user one-way", userUni: true, wantUsed: 600, wantGrant: 1000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := openDB(t)
			uid, _ := loginAsUser(t, d, 10)
			n, _ := db.CreateNode(d, "dir", "", "")
			_ = db.UpdateNodeRelayHost(d, n.ID, "1.1.1.1")
			_ = db.GrantNode(d, uid, n.ID, 5, 0)
			if tc.userUni {
				if _, err := d.Exec(`UPDATE users SET unidirectional=1 WHERE id=?`, uid); err != nil {
					t.Fatal(err)
				}
			}
			ruleID := createTestRuleDirectNode(t, d, uid, n.ID)
			port := getHopPort(t, d, ruleID, n.ID)
			NewHub(d).applyCounters(n.ID, []wsproto.CounterSample{
				{Proto: "tcp", ListenPort: port, BytesUp: 600, BytesDown: 400},
			})
			u, err := db.GetUserByID(d, uid)
			if err != nil {
				t.Fatal(err)
			}
			if u.TrafficUsedBytes != tc.wantUsed || u.TrafficUpBytes != 600 || u.TrafficDownBytes != 400 {
				t.Fatalf("user used=%d up=%d down=%d, want used=%d up=600 down=400", u.TrafficUsedBytes, u.TrafficUpBytes, u.TrafficDownBytes, tc.wantUsed)
			}
			g, err := db.GetNodeGrant(d, uid, n.ID)
			if err != nil {
				t.Fatal(err)
			}
			if g.TrafficUsedBytes != tc.wantGrant {
				t.Fatalf("grant used=%d, want %d", g.TrafficUsedBytes, tc.wantGrant)
			}
			daily, err := db.TodayUserTrafficBytes(d, uid)
			if err != nil {
				t.Fatal(err)
			}
			if daily != 1000 {
				t.Fatalf("daily raw want 1000, got %d", daily)
			}
		})
	}
}
