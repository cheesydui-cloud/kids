package db

import (
	"database/sql"
	"testing"
	"time"
)

func TestAddUserNodeTraffic(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "n1")
	grantNode(t, d, uid, nid)

	if err := AddUserNodeTraffic(d, uid, nid, 1000); err != nil {
		t.Fatal(err)
	}
	g, err := GetNodeGrant(d, uid, nid)
	if err != nil {
		t.Fatal(err)
	}
	if g.TrafficUsedBytes != 1000 {
		t.Fatalf("want 1000, got %d", g.TrafficUsedBytes)
	}

	// accumulate
	if err := AddUserNodeTraffic(d, uid, nid, 500); err != nil {
		t.Fatal(err)
	}
	g, _ = GetNodeGrant(d, uid, nid)
	if g.TrafficUsedBytes != 1500 {
		t.Fatalf("want 1500, got %d", g.TrafficUsedBytes)
	}
	if _, err := d.Exec(`UPDATE user_nodes SET cycle_raw=1500 WHERE user_id=? AND node_id=?`, uid, nid); err != nil {
		t.Fatal(err)
	}
	if err := ResetUserNodeTraffic(d, uid, nid); err != nil {
		t.Fatal(err)
	}
	g, _ = GetNodeGrant(d, uid, nid)
	if g.TrafficUsedBytes != 0 || g.CycleRaw != 0 {
		t.Fatalf("grant reset used=%d cycle_raw=%d", g.TrafficUsedBytes, g.CycleRaw)
	}
}

func TestResetAllUserTraffic(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	n1 := createTestNode(t, d, "a")
	n2 := createTestNode(t, d, "b")
	grantNode(t, d, uid, n1)
	grantNode(t, d, uid, n2)

	_ = AddUserTraffic(d, uid, 5000)
	_ = AddUserNodeTraffic(d, uid, n1, 2000)
	_ = AddUserNodeTraffic(d, uid, n2, 3000)
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-01-01T00', ?, 0, 11, 22, 0)`, uid); err != nil {
		t.Fatal(err)
	}

	if err := ResetAllUserTraffic(d, uid); err != nil {
		t.Fatal(err)
	}
	u, _ := GetUserByID(d, uid)
	if u.TrafficUsedBytes != 0 || u.TotalTrafficUsedBytes != 0 || u.TrafficUpBytes != 0 || u.TrafficDownBytes != 0 || u.TotalTrafficUpBytes != 0 || u.TotalTrafficDownBytes != 0 {
		t.Fatalf("global not reset: used=%d total=%d up=%d down=%d life=%d/%d", u.TrafficUsedBytes, u.TotalTrafficUsedBytes, u.TrafficUpBytes, u.TrafficDownBytes, u.TotalTrafficUpBytes, u.TotalTrafficDownBytes)
	}
	g1, _ := GetNodeGrant(d, uid, n1)
	g2, _ := GetNodeGrant(d, uid, n2)
	if g1.TrafficUsedBytes != 0 || g2.TrafficUsedBytes != 0 {
		t.Fatalf("per-node not reset: %d, %d", g1.TrafficUsedBytes, g2.TrafficUsedBytes)
	}
}

func TestResetAllUserTrafficClearsRuleCounters(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	other := createTestUser(t, d)
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-01-01T00', ?, 1, 10, 0, 5000)`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-01-01T00', ?, 1, 10, 0, 6000)`, other); err != nil {
		t.Fatal(err)
	}

	if err := ResetAllUserTraffic(d, uid); err != nil {
		t.Fatal(err)
	}

	var mine int
	if err := d.QueryRow(`SELECT COUNT(*) FROM traffic WHERE user_id=?`, uid).Scan(&mine); err != nil {
		t.Fatal(err)
	}
	if mine != 0 {
		t.Fatalf("admin reset left %d ledger rows; displayed lifetime would disagree with total_billed", mine)
	}
	var billed int64
	if err := d.QueryRow(`SELECT billed FROM traffic WHERE user_id=?`, other).Scan(&billed); err != nil {
		t.Fatal(err)
	}
	if billed != 6000 {
		t.Fatalf("another user's ledger must be untouched, got %d", billed)
	}
}

// SegmentFirstHops maps each logical segment's first hop position to the
// segment's logical node. Per-grant accounting charges a segment once, at that
// first hop; every hop of a segment carries the same bytes.
func TestSegmentFirstHops(t *testing.T) {
	d := openTestDB(t)
	a, _ := CreateNode(d, "e", "", "")
	b, _ := CreateNode(d, "m1", "", "")
	c, _ := CreateNode(d, "m2", "", "")
	_ = UpdateNodeRelayHost(d, a.ID, "1.1.1.1")
	_ = UpdateNodeRelayHost(d, b.ID, "2.2.2.2")
	_ = UpdateNodeRelayHost(d, c.ID, "3.3.3.3")
	r := &Rule{NodeID: a.ID, Name: "x", Proto: "tcp", ExitHost: "9.9.9.9", ExitPort: 443}
	tx, _ := d.Begin()
	id, _ := CreateRule(tx, r)
	r.ID = id
	// entry segment a; a middle-layer segment carrying both b and c (both hops
	// share the layer's logical node id b.ID as their via).
	_, _, _, err := RegenerateRule(tx, r, []HopInput{
		{NodeID: a.ID, Mode: "userspace", ViaNodeID: a.ID},
		{NodeID: b.ID, Mode: "userspace", ViaNodeID: b.ID},
		{NodeID: c.ID, Mode: "userspace", ViaNodeID: b.ID},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	m, err := SegmentFirstHops(d, []int64{id})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]int64{0: a.ID, 1: b.ID}
	if len(m[id]) != 2 || m[id][0] != want[0] || m[id][1] != want[1] {
		t.Fatalf("segment firsts want %v, got %v", want, m[id])
	}
}

func TestCheckAndResetTrafficCycle(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "n")
	grantNode(t, d, uid, nid)

	// reset_days=0 means never reset
	u, _ := GetUserByID(d, uid)
	reset, _ := CheckAndResetTrafficCycle(d, u)
	if reset {
		t.Fatal("reset_days=0 should not trigger reset")
	}

	// set reset_days=30, created_at=31 days ago, add traffic
	past := now() - 31*86400
	if _, err := d.Exec(`UPDATE users SET traffic_reset_days=30, created_at=? WHERE id=?`, past, uid); err != nil {
		t.Fatal(err)
	}
	// An hour from the previous window stays in the lifetime direction sum.
	// The migration lump and the summary hour must not join that sum.
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2020-01-01T00', ?, 7, 33, 44, 0)`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2020-01-01T00', ?, 0, 800, 0, 0)`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('1970-01-01T00', ?, 0, 900, 0, 900)`, uid); err != nil {
		t.Fatal(err)
	}
	_ = AddUserTraffic(d, uid, 9999)
	_ = AddUserNodeTraffic(d, uid, nid, 8888)

	u, _ = GetUserByID(d, uid)
	reset, _ = CheckAndResetTrafficCycle(d, u)
	if !reset {
		t.Fatal("should have reset after 31 days with 30-day cycle")
	}
	u, _ = GetUserByID(d, uid)
	if u.TrafficUsedBytes != 0 || u.TrafficUpBytes != 0 || u.TrafficDownBytes != 0 {
		t.Fatalf("cycle counters not reset: used=%d up=%d down=%d", u.TrafficUsedBytes, u.TrafficUpBytes, u.TrafficDownBytes)
	}
	if u.TotalTrafficUpBytes != 33 || u.TotalTrafficDownBytes != 44 {
		t.Fatalf("lifetime directional ledger must survive cycle reset, got %d/%d", u.TotalTrafficUpBytes, u.TotalTrafficDownBytes)
	}
	g, _ := GetNodeGrant(d, uid, nid)
	if g.TrafficUsedBytes != 0 {
		t.Fatalf("per-node not reset: %d", g.TrafficUsedBytes)
	}

	// calling again in the same cycle should not reset
	_ = AddUserTraffic(d, uid, 100)
	u, _ = GetUserByID(d, uid)
	reset, _ = CheckAndResetTrafficCycle(d, u)
	if reset {
		t.Fatal("should not reset again in same cycle")
	}
	u, _ = GetUserByID(d, uid)
	if u.TrafficUsedBytes != 100 {
		t.Fatalf("traffic should remain at 100, got %d", u.TrafficUsedBytes)
	}
}

// A cycle rollover clears the cycle counters and moves cycle_start.
// Lifetime billed and the hourly ledger stay. A full admin reset also
// clears lifetime billed and deletes the user's ledger rows so the
// displayed lifetime matches the counter.
func TestCycleResetKeepsLedgerAndLifetimeBilled(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "keep")
	grantNode(t, d, uid, nid)
	past := now() - 31*86400
	if _, err := d.Exec(`UPDATE users SET traffic_reset_days=30, created_at=?, cycle_billed=50, total_billed=80, cycle_carry=250, cycle_start=1 WHERE id=?`, past, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE user_nodes SET cycle_raw=40 WHERE user_id=? AND node_id=?`, uid, nid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO user_landing_exits(user_id, host, port, present, used_bytes, cycle_raw) VALUES (?, 'exit.example', 443, 1, 9, 9)`, uid); err != nil {
		t.Fatal(err)
	}
	res, err := d.Exec(`INSERT INTO rules(node_id, owner_id, name, proto, exit_host, exit_port, created_at) VALUES (?,?, 'r', 'tcp', '8.8.8.8', 443, 0)`, nid, uid)
	if err != nil {
		t.Fatal(err)
	}
	ruleID, _ := res.LastInsertId()
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2020-01-01T00', ?, ?, 10, 20, 30)`, uid, ruleID); err != nil {
		t.Fatal(err)
	}

	u, _ := GetUserByID(d, uid)
	reset, err := CheckAndResetTrafficCycle(d, u)
	if err != nil || !reset {
		t.Fatalf("reset=%v err=%v", reset, err)
	}
	u, _ = GetUserByID(d, uid)
	if u.CycleBilled != 0 || u.CycleCarry != 0 {
		t.Fatalf("cycle counters billed=%d carry=%d", u.CycleBilled, u.CycleCarry)
	}
	if u.TotalBilled != 80 {
		t.Fatalf("total_billed = %d, want 80", u.TotalBilled)
	}
	if u.CycleStart <= 1 {
		t.Fatalf("cycle_start = %d, want it moved forward", u.CycleStart)
	}
	g, _ := GetNodeGrant(d, uid, nid)
	if g.CycleRaw != 0 {
		t.Fatalf("line cycle_raw = %d", g.CycleRaw)
	}
	var exitRaw, billed int64
	if err := d.QueryRow(`SELECT cycle_raw FROM user_landing_exits WHERE user_id=?`, uid).Scan(&exitRaw); err != nil {
		t.Fatal(err)
	}
	if exitRaw != 0 {
		t.Fatalf("exit cycle_raw = %d", exitRaw)
	}
	if err := d.QueryRow(`SELECT billed FROM traffic WHERE user_id=? AND rule_id=?`, uid, ruleID).Scan(&billed); err != nil {
		t.Fatal(err)
	}
	if billed != 30 {
		t.Fatalf("ledger billed = %d", billed)
	}

	if _, err := d.Exec(`UPDATE users SET total_billed=80, cycle_billed=5 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	if err := ResetAllUserTraffic(d, uid); err != nil {
		t.Fatal(err)
	}
	u, _ = GetUserByID(d, uid)
	if u.TotalBilled != 0 || u.CycleBilled != 0 {
		t.Fatalf("full reset billed cycle=%d total=%d", u.CycleBilled, u.TotalBilled)
	}
	var left int
	if err := d.QueryRow(`SELECT COUNT(*) FROM traffic WHERE user_id=?`, uid).Scan(&left); err != nil || left != 0 {
		t.Fatalf("admin reset left %d ledger rows, err=%v", left, err)
	}
}

func TestParseBusinessDateEndShanghaiEOD(t *testing.T) {
	got, err := ParseBusinessDateEnd("2026-08-15")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 8, 15, 23, 59, 59, 0, panelBusinessLocation).Unix()
	if got != want {
		t.Fatalf("expiry = %d, want Shanghai EOD %d", got, want)
	}
	utcMidnight := time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC).Unix()
	if got == utcMidnight {
		t.Fatal("must not store UTC midnight")
	}
}

func TestParseBusinessDateEndShanghaiDateTime(t *testing.T) {
	got, err := ParseBusinessDateEnd("2026-08-22 18:30")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 8, 22, 18, 30, 0, 0, panelBusinessLocation).Unix()
	if got != want {
		t.Fatalf("datetime = %d, want %d", got, want)
	}
	got, err = ParseBusinessDateEnd("2026-08-22T09:05:00")
	if err != nil {
		t.Fatal(err)
	}
	want = time.Date(2026, 8, 22, 9, 5, 0, 0, panelBusinessLocation).Unix()
	if got != want {
		t.Fatalf("T-separator = %d, want %d", got, want)
	}
}

func TestCheckAndResetTrafficCycleZerosRuleHops(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "cycle-hops")
	grantNode(t, d, uid, nid)
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2020-01-01T00', ?, 1, 10, 0, 5000)`, uid); err != nil {
		t.Fatal(err)
	}
	if err := UpsertCounterCursor(d, CounterCursor{NodeID: nid, HopKey: "hk", Proto: "tcp", Port: 21001, CumUp: 777, CumDown: 1}); err != nil {
		t.Fatal(err)
	}
	past := now() - 31*86400
	if _, err := d.Exec(`UPDATE users SET traffic_reset_days=30, created_at=? WHERE id=?`, past, uid); err != nil {
		t.Fatal(err)
	}
	u, _ := GetUserByID(d, uid)
	reset, err := CheckAndResetTrafficCycle(d, u)
	if err != nil || !reset {
		t.Fatalf("reset=%v err=%v", reset, err)
	}
	var billed int64
	if err := d.QueryRow(`SELECT billed FROM traffic WHERE user_id=?`, uid).Scan(&billed); err != nil || billed != 5000 {
		t.Fatalf("cycle reset deleted the ledger, billed=%d err=%v", billed, err)
	}
	var cum int64
	if err := d.QueryRow(`SELECT cum_up FROM counter_cursor WHERE node_id=? AND hop_key='hk'`, nid).Scan(&cum); err != nil || cum != 777 {
		t.Fatalf("cycle reset moved the counter cursor, cum_up=%d err=%v", cum, err)
	}
	g, _ := GetNodeGrant(d, uid, nid)
	if g.CycleRaw != 0 {
		t.Fatalf("line cycle_raw = %d", g.CycleRaw)
	}
}

func TestNodesExceedingQuota(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	n1 := createTestNode(t, d, "q1")
	n2 := createTestNode(t, d, "q2")
	grantNode(t, d, uid, n1)
	grantNode(t, d, uid, n2)

	// set n1 quota=1000, used=1000 (exactly at limit = exceeded)
	d.Exec(`UPDATE user_nodes SET traffic_quota_bytes=1000, cycle_raw=1000 WHERE user_id=? AND node_id=?`, uid, n1)
	// n2 no quota (0)
	exceeded, err := NodesExceedingQuota(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(exceeded) != 1 || exceeded[0] != n1 {
		t.Fatalf("want [%d], got %v", n1, exceeded)
	}
}

// TestActiveRuleHopsForPushCompositeQuota verifies that a composite node's
// per-grant quota is enforced in ActiveRuleHopsForPush. The quota is tracked on
// the composite's user_nodes row (its logical node); every physical hop of the
// composite carries the composite id as its via_node_id, so the logical-segment
// match suppresses the whole chain when that grant is exhausted.
func TestActiveRuleHopsForPushCompositeQuota(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)

	// Create a composite node and one physical hop node.
	compID := createTestNode(t, d, "composite")
	physID := createTestNode(t, d, "phys")
	d.Exec(`UPDATE nodes SET node_type='composite', relay_host='10.0.0.1' WHERE id=?`, compID)
	d.Exec(`UPDATE nodes SET relay_host='10.0.0.2' WHERE id=?`, physID)

	// Grant both; set a quota on the composite node only.
	if err := GrantNode(d, uid, compID, 10, 1000); err != nil {
		t.Fatal(err)
	}
	if err := GrantNode(d, uid, physID, 10, 0); err != nil {
		t.Fatal(err)
	}

	// Create a rule on the composite node with the physical node as its hop.
	ownerID := sql.NullInt64{Valid: true, Int64: uid}
	r := &Rule{NodeID: compID, OwnerID: ownerID, Name: "r", Proto: "tcp", ExitHost: "1.2.3.4", ExitPort: 80}
	ruleID, err := CreateRule(d, r)
	if err != nil {
		t.Fatal(err)
	}
	// Insert a rule_hop manually on the physical node. Its via is the composite
	// (the entry segment's via is rules.node_id), which is how RegenerateRule
	// records a composite chain's hops.
	if _, err := d.Exec(`INSERT INTO rule_hops(rule_id,position,node_id,proto,listen_port,target_host,target_port,mode,comment,via_node_id) VALUES (?,0,?,'tcp',12345,'1.2.3.4',80,'kernel','',?)`, ruleID, physID, compID); err != nil {
		t.Fatal(err)
	}

	// Before quota is hit: hop should be included.
	hops, err := ActiveRuleHopsForPush(d, physID)
	if err != nil {
		t.Fatal(err)
	}
	if len(hops) != 1 {
		t.Fatalf("before quota: want 1 hop, got %d", len(hops))
	}

	// Exceed the composite node's quota.
	d.Exec(`UPDATE user_nodes SET cycle_raw=1000 WHERE user_id=? AND node_id=?`, uid, compID)

	// After quota is hit: hop must be excluded.
	hops, err = ActiveRuleHopsForPush(d, physID)
	if err != nil {
		t.Fatal(err)
	}
	if len(hops) != 0 {
		t.Fatalf("after quota exceeded: want 0 hops, got %d", len(hops))
	}
}

// The via_node_id backfill assigns each physical hop the logical segment it
// belongs to. A composite-entry chain is a single entry segment, so every hop
// keeps the composite entry id and the whole chain bills and suppresses on the
// composite grant. An explicit-hops chain (non-composite entry) is one segment
// per hop, so each hop must carry its own node id — otherwise a downstream hop's
// per-node grant would stop metering and quota-suppressing. This pins that
// per-hop rewrite, and that composite-entry chains are left on the entry id.
func TestLegacyChainBackfillPerHopSegments(t *testing.T) {
	d := openTestDB(t)

	plain, _ := CreateNode(d, "plain-entry", "", "") // node_type 'remote'
	relay, _ := CreateNode(d, "relay", "", "")
	comp, _ := CreateNode(d, "comp-entry", "", "")
	if _, err := d.Exec(`UPDATE nodes SET node_type='composite' WHERE id=?`, comp.ID); err != nil {
		t.Fatal(err)
	}
	child, _ := CreateNode(d, "comp-child", "", "")

	insertRule := func(entryNodeID int64) int64 {
		res, err := d.Exec(`INSERT INTO rules(node_id, proto, exit_host, exit_port, created_at) VALUES (?, 'tcp', '9.9.9.9', 443, ?)`, entryNodeID, now())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	// via = entryNodeID for every hop reproduces the first backfill
	// (via_node_id = rules.node_id) before the per-segment refinement runs.
	port := 20000
	insertHop := func(ruleID, position, hopNode, via int64) {
		port++
		if _, err := d.Exec(`INSERT INTO rule_hops(rule_id, position, node_id, proto, listen_port, target_host, target_port, via_node_id)
			VALUES (?, ?, ?, 'tcp', ?, '127.0.0.1', 443, ?)`, ruleID, position, hopNode, port, via); err != nil {
			t.Fatal(err)
		}
	}

	explicitRule := insertRule(plain.ID)
	insertHop(explicitRule, 0, plain.ID, plain.ID)
	insertHop(explicitRule, 1, relay.ID, plain.ID)

	compRule := insertRule(comp.ID)
	insertHop(compRule, 0, child.ID, comp.ID)
	insertHop(compRule, 1, relay.ID, comp.ID)

	// The refining statement verbatim from migration 0033: explicit-hops chains
	// get each hop's via rewritten to its own node; composite-entry chains are
	// left untouched.
	if _, err := d.Exec(`UPDATE rule_hops SET via_node_id = node_id
		WHERE rule_id IN (SELECT r.id FROM rules r JOIN nodes n ON n.id = r.node_id WHERE n.node_type != 'composite')`); err != nil {
		t.Fatal(err)
	}

	viaOf := func(ruleID, position int64) int64 {
		var via int64
		if err := d.QueryRow(`SELECT via_node_id FROM rule_hops WHERE rule_id=? AND position=?`, ruleID, position).Scan(&via); err != nil {
			t.Fatal(err)
		}
		return via
	}

	if got := viaOf(explicitRule, 0); got != plain.ID {
		t.Fatalf("explicit entry hop via: want %d, got %d", plain.ID, got)
	}
	if got := viaOf(explicitRule, 1); got != relay.ID {
		t.Fatalf("explicit downstream hop via: want own node %d, got %d", relay.ID, got)
	}
	if got := viaOf(compRule, 0); got != comp.ID {
		t.Fatalf("composite hop 0 via: want entry %d, got %d", comp.ID, got)
	}
	if got := viaOf(compRule, 1); got != comp.ID {
		t.Fatalf("composite hop 1 via: want entry %d, got %d", comp.ID, got)
	}
}

// dayKey must follow Asia/Shanghai even when the process Local zone is UTC,
// otherwise a China operator sees "当日流量" keep yesterday's volume past 0:00.
func TestDayKeyUsesShanghaiBusinessDay(t *testing.T) {
	// 2026-07-20 19:30 UTC == 2026-07-21 03:30 Asia/Shanghai
	utc := time.Date(2026, 7, 20, 19, 30, 0, 0, time.UTC)
	if got, want := dayKey(utc), "2026-07-21"; got != want {
		t.Fatalf("dayKey(UTC evening) = %s, want Shanghai next day %s", got, want)
	}
	// Still the previous Shanghai day just before midnight CST.
	before := time.Date(2026, 7, 20, 15, 59, 0, 0, time.UTC) // 23:59 CST
	if got, want := dayKey(before), "2026-07-20"; got != want {
		t.Fatalf("dayKey before CST midnight = %s, want %s", got, want)
	}
}

func TestTodayRawTrafficBytesShanghaiDay(t *testing.T) {
	d := openTestDB(t)
	nid := createTestNode(t, d, "raw")
	// Seed a row on "yesterday" Shanghai and one on "today"; only today sums.
	today := dayKey(time.Now())
	yesterday := dayKey(time.Now().Add(-24 * time.Hour))
	if _, err := d.Exec(`INSERT INTO traffic_node(hour, node_id, up, down) VALUES(?,?,?,0)`,
		yesterday+"T00", nid, 9_000_000_000); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic_node(hour, node_id, up, down) VALUES(?,?,?,0)`,
		today+"T00", nid, 123); err != nil {
		t.Fatal(err)
	}
	got, err := TodayRawTrafficBytes(d)
	if err != nil {
		t.Fatal(err)
	}
	if got != 123 {
		t.Fatalf("TodayRawTrafficBytes = %d, want only today's 123 (not yesterday)", got)
	}
}

func TestTodayUserTrafficBytesShanghaiDay(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	today := dayKey(time.Now())
	yesterday := dayKey(time.Now().Add(-24 * time.Hour))
	if err := AddUserDailyTraffic(d, uid, 50); err != nil {
		t.Fatal(err)
	}
	// Second add same day should accumulate.
	if err := AddUserDailyTraffic(d, uid, 70); err != nil {
		t.Fatal(err)
	}
	// Seed a yesterday row that must not be counted.
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,0,?,0,0)`,
		yesterday+"T00", uid, 9_000_000_000); err != nil {
		t.Fatal(err)
	}
	got, err := TodayUserTrafficBytes(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if got != 120 {
		t.Fatalf("TodayUserTrafficBytes = %d, want 120 for day %s", got, today)
	}
	// Unknown user → 0, no error.
	z, err := TodayUserTrafficBytes(d, uid+9999)
	if err != nil || z != 0 {
		t.Fatalf("missing user: got %d err %v", z, err)
	}
}

func TestYesterdayUserTrafficBytesShanghaiDay(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	today := dayKey(time.Now())
	yesterday := dayKey(time.Now().Add(-24 * time.Hour))
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,0,?,0,0)`,
		today+"T00", uid, 11); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,0,?,0,0)`,
		yesterday+"T00", uid, 77); err != nil {
		t.Fatal(err)
	}
	got, err := YesterdayUserTrafficBytes(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if got != 77 {
		t.Fatalf("YesterdayUserTrafficBytes = %d, want 77 (day %s)", got, yesterday)
	}
	// Today must remain independent.
	td, err := TodayUserTrafficBytes(d, uid)
	if err != nil || td != 11 {
		t.Fatalf("TodayUserTrafficBytes = %d err %v, want 11", td, err)
	}
	if DayKeyYesterday() != yesterday {
		t.Fatalf("DayKeyYesterday=%s want %s", DayKeyYesterday(), yesterday)
	}
}

func TestTodayUserRawTrafficBytesNoRate(t *testing.T) {
	d := openTestDB(t)
	a := createTestUser(t, d)
	b := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET billing_rate_milli=2000, cycle_billed=200 WHERE id=?`, a); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE users SET billing_rate_milli=3000, cycle_billed=120 WHERE id=?`, b); err != nil {
		t.Fatal(err)
	}
	if err := AddUserDailyTraffic(d, a, 100); err != nil {
		t.Fatal(err)
	}
	if err := AddUserDailyTraffic(d, b, 40); err != nil {
		t.Fatal(err)
	}
	yesterday := dayKey(time.Now().Add(-24 * time.Hour))
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,0,?,0,0)`,
		yesterday+"T00", a, 9_000_000_000); err != nil {
		t.Fatal(err)
	}
	got, err := TodayUserRawTrafficBytes(d)
	if err != nil {
		t.Fatal(err)
	}
	if got != 140 {
		t.Fatalf("TodayUserRawTrafficBytes = %d, want 140 (raw, no rate)", got)
	}
	billed, err := TotalBillableUserTrafficBytes(d)
	if err != nil {
		t.Fatal(err)
	}
	if billed != 320 {
		t.Fatalf("TotalBillableUserTrafficBytes = %d, want 200+120", billed)
	}
}

func TestMonthUserRawTrafficBytesIgnoresRateAndLastMonth(t *testing.T) {
	d := openTestDB(t)
	a := createTestUser(t, d)
	b := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET billing_rate_milli=2000 WHERE id=?`, a); err != nil {
		t.Fatal(err)
	}
	if err := AddUserDailyTraffic(d, a, 100); err != nil {
		t.Fatal(err)
	}
	if err := AddUserDailyTraffic(d, b, 40); err != nil {
		t.Fatal(err)
	}
	today := dayKey(time.Now())
	thisMonth := monthKey(time.Now())
	extra := thisMonth + "-01"
	if extra == today {
		extra = thisMonth + "-15"
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,0,?,0,0)`,
		extra+"T00", a, 25); err != nil {
		t.Fatal(err)
	}
	lastMonth := monthKey(time.Now().AddDate(0, -1, 0)) + "-15"
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,0,?,0,0)`,
		lastMonth+"T00", a, 9_000_000_000); err != nil {
		t.Fatal(err)
	}
	got, err := MonthUserRawTrafficBytes(d)
	if err != nil {
		t.Fatal(err)
	}
	if got != 165 {
		t.Fatalf("MonthUserRawTrafficBytes = %d, want 165 (raw this month, no rate)", got)
	}
}

func TestLast24hRawTrafficFillsMissingHours(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	now := time.Now()
	cur := hourKey(now)
	prev := hourKey(now.Add(-2 * time.Hour))
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,1,70,30,0)`, cur, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,1,50,0,0)`, prev, uid); err != nil {
		t.Fatal(err)
	}
	// A day lump at the same hour stays on the curve so it still matches 今日.
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,0,7,0,0)`, cur, uid); err != nil {
		t.Fatal(err)
	}
	// Physical rows stack hops. They must not be drawn.
	if _, err := d.Exec(`INSERT INTO traffic_node(hour, node_id, up, down) VALUES(?,1,9999,9999)`, cur); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic_node(hour, node_id, up, down) VALUES(?,0,8888,0)`, prev); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES('1970-01-01T00',?,0,5000,0,5000)`, uid); err != nil {
		t.Fatal(err)
	}
	got, err := Last24hRawTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 24 {
		t.Fatalf("len=%d want 24", len(got))
	}
	if got[23].Hour != cur {
		t.Fatalf("last hour=%s want %s", got[23].Hour, cur)
	}
	if got[23].Bytes != 107 {
		t.Fatalf("current hour bytes=%d want 107", got[23].Bytes)
	}
	if got[21].Hour != prev || got[21].Bytes != 50 {
		t.Fatalf("hour-2 = %+v want %s/50", got[21], prev)
	}
	if got[22].Bytes != 0 {
		t.Fatalf("missing hour should be 0, got %d", got[22].Bytes)
	}
	var sum int64
	for _, p := range got {
		sum += p.Bytes
	}
	if sum != 157 {
		t.Fatalf("sum=%d want 157", sum)
	}
}

// --- test helpers ---

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func createTestUser(t *testing.T, d *sql.DB) int64 {
	t.Helper()
	id, err := CreateUser(d, "testuser-"+RandToken(4), "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func createTestNode(t *testing.T, d *sql.DB, name string) int64 {
	t.Helper()
	n, err := CreateNode(d, name+"-"+RandToken(4), "", "")
	if err != nil {
		t.Fatal(err)
	}
	return n.ID
}

func grantNode(t *testing.T, d *sql.DB, uid, nid int64) {
	t.Helper()
	if err := GrantNode(d, uid, nid, 10, 0); err != nil {
		t.Fatal(err)
	}
}
