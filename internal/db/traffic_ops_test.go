package db

import (
	"strings"
	"testing"
)

func TestUnidirectionalMigrationReportPrintsOnly(t *testing.T) {
	d := openTestDB(t)
	a := createTestUser(t, d)
	b := createTestUser(t, d)
	c := createTestUser(t, d)
	uniNode := createTestNode(t, d, "uni")
	twoNode := createTestNode(t, d, "two")
	if _, err := d.Exec(`UPDATE users SET unidirectional=1 WHERE id=?`, b); err != nil {
		t.Fatal(err)
	}
	// The node column is gone. A frozen hop_map.one_way is what the report lists,
	// and only when the account itself is still two-way.
	insertOwnedHop := func(uid, nid int64, port int, oneWay bool) {
		t.Helper()
		res, err := d.Exec(`INSERT INTO rules(node_id, owner_id, name, proto, exit_host, exit_port, created_at) VALUES (?,?, 'r', 'tcp', '1.1.1.1', 443, 0)`, nid, uid)
		if err != nil {
			t.Fatal(err)
		}
		rid, _ := res.LastInsertId()
		if _, err := d.Exec(`INSERT INTO rule_hops(rule_id, position, node_id, proto, listen_port, target_host, target_port) VALUES (?,0,?,?,?,'1.1.1.1',443)`, rid, nid, "tcp", port); err != nil {
			t.Fatal(err)
		}
		if err := InsertHopMap(d, HopMapEntry{NodeID: nid, HopKey: "hk-" + string(rune('a'+port%26)) + string(rune('0'+port%10)), Proto: "tcp", Port: port, UserID: uid, OneWay: oneWay}); err != nil {
			t.Fatal(err)
		}
	}
	insertOwnedHop(a, uniNode, 12001, true)
	insertOwnedHop(b, uniNode, 12002, true)
	insertOwnedHop(c, twoNode, 12003, false)

	var userBefore int
	if err := d.QueryRow(`SELECT unidirectional FROM users WHERE id=?`, a).Scan(&userBefore); err != nil {
		t.Fatal(err)
	}

	rows, err := UnidirectionalMigrationReport(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].UserID != a || rows[0].NodeID != uniNode {
		t.Fatalf("report = %+v, want only user %d on node %d", rows, a, uniNode)
	}
	text := FormatUnidirectionalReport(nil)
	if !strings.Contains(text, "没有用户在单向节点上持有规则且自身未开单向") {
		t.Fatalf("empty report = %q", text)
	}

	var userAfter int
	if err := d.QueryRow(`SELECT unidirectional FROM users WHERE id=?`, a).Scan(&userAfter); err != nil {
		t.Fatal(err)
	}
	if userAfter != userBefore {
		t.Fatalf("report wrote user unidirectional %d→%d", userBefore, userAfter)
	}
}

func TestVerifyTrafficRecomputesUserCountersOnly(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "line")
	grantNode(t, d, uid, nid)
	cycleHour := "2026-06-01T10"
	ts, ok := parseLedgerHour(cycleHour)
	if !ok {
		t.Fatal("cycle hour did not parse")
	}
	if _, err := d.Exec(`UPDATE users SET unidirectional=0, billing_rate_milli=1500, cycle_start=?, cycle_billed=1, total_billed=1, cycle_carry=9 WHERE id=?`, ts, uid); err != nil {
		t.Fatal(err)
	}
	// Before the cycle: lifetime only.
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-06-01T09', ?, 1, 10, 0, 15)`, uid); err != nil {
		t.Fatal(err)
	}
	// 3 chargeable bytes at 1500 milli → billed 5, carry -500. Two rules share the hour.
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES (?, ?, 1, 2, 0, 3)`, cycleHour, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES (?, ?, 2, 0, 1, 2)`, cycleHour, uid); err != nil {
		t.Fatal(err)
	}
	// Next hour continues the carry: chargeable 1 → billed 1, carry 0.
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-06-01T11', ?, 1, 1, 0, 1)`, uid); err != nil {
		t.Fatal(err)
	}
	// Sentinel and garbage stay in the lifetime total and out of the cycle.
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('1970-01-01T00', ?, 0, 100, 0, 100)`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('not-a-hour', ?, 9, 4, 0, 7)`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE user_nodes SET cycle_raw=40, traffic_quota_bytes=1000 WHERE user_id=? AND node_id=?`, uid, nid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO user_landing_exits(user_id, host, port, present, quota_bytes, used_bytes, cycle_raw) VALUES (?, 'exit.example', 443, 1, 500, 9, 9)`, uid); err != nil {
		t.Fatal(err)
	}

	rep, err := VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Users) != 1 {
		t.Fatalf("users = %+v", rep.Users)
	}
	u := rep.Users[0]
	// cycle billed = 3+2+1 = 6. total = 15+5+1+100+7 = 128.
	if u.RecomputedCycleBilled != 6 || u.RecomputedTotalBilled != 128 || u.RecomputedCycleCarry != 0 {
		t.Fatalf("recomputed cycle=%d total=%d carry=%d", u.RecomputedCycleBilled, u.RecomputedTotalBilled, u.RecomputedCycleCarry)
	}
	if rep.UserDrift() != 1 {
		t.Fatalf("drift = %d", rep.UserDrift())
	}
	if len(rep.Lines) != 1 || rep.Lines[0].Note != "not recomputed" || rep.Lines[0].CycleRaw != 40 {
		t.Fatalf("lines = %+v", rep.Lines)
	}
	if len(rep.Exits) != 1 || rep.Exits[0].Note != "not recomputed" {
		t.Fatalf("exits = %+v", rep.Exits)
	}
	text := FormatTrafficVerify(rep)
	if !strings.Contains(text, "不计入漂移") {
		t.Fatalf("report hid the not-recomputed note:\n%s", text)
	}

	n, err := FixUserTrafficCounters(d, rep)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("fixed %d", n)
	}
	var cycleRaw int64
	if err := d.QueryRow(`SELECT cycle_raw FROM user_nodes WHERE user_id=?`, uid).Scan(&cycleRaw); err != nil {
		t.Fatal(err)
	}
	if cycleRaw != 40 {
		t.Fatalf("fix rewrote line cycle_raw to %d", cycleRaw)
	}
	var exitRaw int64
	if err := d.QueryRow(`SELECT cycle_raw FROM user_landing_exits WHERE user_id=?`, uid).Scan(&exitRaw); err != nil {
		t.Fatal(err)
	}
	if exitRaw != 9 {
		t.Fatalf("fix rewrote exit cycle_raw to %d", exitRaw)
	}
	again, err := VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if again.UserDrift() != 0 {
		t.Fatalf("drift after fix = %d %+v", again.UserDrift(), again.Users)
	}
	var billed, total, carry int64
	if err := d.QueryRow(`SELECT cycle_billed, total_billed, cycle_carry FROM users WHERE id=?`, uid).Scan(&billed, &total, &carry); err != nil {
		t.Fatal(err)
	}
	if billed != 6 || total != 128 || carry != 0 {
		t.Fatalf("stored after fix = %d %d %d", billed, total, carry)
	}
}

func TestVerifyCarryMismatchIsNotDrift(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	ts, _ := parseLedgerHour("2026-06-01T10")
	if _, err := d.Exec(`UPDATE users SET billing_rate_milli=1000, cycle_start=?, cycle_billed=4, total_billed=4, cycle_carry=9 WHERE id=?`, ts, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-06-01T10', ?, 1, 4, 0, 4)`, uid); err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserDrift() != 0 {
		t.Fatalf("carry-only mismatch counted as drift: %+v", rep.Users)
	}
	if !rep.Users[0].CarryNote() {
		t.Fatalf("carry note missing: %+v", rep.Users[0])
	}
	text := FormatTrafficVerify(rep)
	if !strings.Contains(text, "carry 提示") {
		t.Fatalf("report hid the carry note:\n%s", text)
	}
	n, err := FixUserTrafficCounters(d, rep)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("fix rewrote %d users on a carry note", n)
	}
}

func TestVerifyTrafficOneWayCarryUsesUplink(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	ts, _ := parseLedgerHour("2026-06-01T10")
	if _, err := d.Exec(`UPDATE users SET unidirectional=1, billing_rate_milli=1000, cycle_start=? WHERE id=?`, ts, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-06-01T10', ?, 1, 4, 9, 4)`, uid); err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Users[0].RecomputedCycleCarry != 0 || rep.Users[0].RecomputedCycleBilled != 4 {
		t.Fatalf("one-way replay = %+v", rep.Users[0])
	}
}

func TestReconcileDoesNotWriteCursor(t *testing.T) {
	d := openTestDB(t)
	nid := createTestNode(t, d, "n")
	if err := UpsertCounterCursor(d, CounterCursor{NodeID: nid, HopKey: "aaa", Proto: "tcp", Port: 1, CumUp: 10, CumDown: 4}); err != nil {
		t.Fatal(err)
	}
	if err := UpsertCounterCursor(d, CounterCursor{NodeID: nid, HopKey: "bbb", Proto: "tcp", Port: 2, CumUp: 3, CumDown: 0}); err != nil {
		t.Fatal(err)
	}
	cursors, err := ListCounterCursors(d, nid)
	if err != nil {
		t.Fatal(err)
	}
	only := CursorOnlyReport(cursors)
	if len(only) != 2 || only[0].Status != "cursor_only" || only[0].KernelUp != 0 {
		t.Fatalf("cursor only = %+v", only)
	}
	text := FormatReconcile(only, false)
	if !strings.Contains(text, "没有修改游标") || !strings.Contains(text, "内核快照需要已连接的面板") {
		t.Fatalf("format = %q", text)
	}

	rows := ReconcileAgainstCursor(cursors, []KernelCounter{
		{HopKey: "aaa", CumUp: 10, CumDown: 4},
		{HopKey: "ccc", CumUp: 8, CumDown: 1},
		{HopKey: "aaa", CumUp: 7, CumDown: 4}, // later duplicate is a second row; both are compared
	})
	// Two aaa rows: first matches, second is a reset (7 < 10) so differ.
	var match, differ, kernelOnly, cursorOnly int
	for _, row := range rows {
		switch row.Status {
		case "match":
			match++
		case "differ":
			differ++
			if row.HopKey == "aaa" && row.DeltaUp != 7 {
				t.Fatalf("reset delta = %+v", row)
			}
		case "kernel_only":
			kernelOnly++
		case "cursor_only":
			cursorOnly++
		}
	}
	if match != 1 || differ != 1 || kernelOnly != 1 || cursorOnly != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	again, err := ListCounterCursors(d, nid)
	if err != nil {
		t.Fatal(err)
	}
	if again[0].CumUp != 10 || again[1].CumUp != 3 {
		t.Fatalf("cursor changed: %+v", again)
	}
}

func TestShadowUsersUseRawTimesRate(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "n")
	if _, err := d.Exec(`UPDATE users SET cycle_billed=150 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	if err := InsertHopMap(d, HopMapEntry{NodeID: nid, HopKey: "hk", Proto: "tcp", Port: 1, UserID: uid, IsLast: true}); err != nil {
		t.Fatal(err)
	}
	got, err := ShadowUsersForHops(d, nid, []string{"hk"})
	if err != nil {
		t.Fatal(err)
	}
	// The old raw×rate figure is gone. Both sides are the materialized counter.
	if len(got) != 1 || got[0].Legacy != 150 || got[0].CycleBilled != 150 {
		t.Fatalf("shadow = %+v", got)
	}
	empty, err := ShadowUsersForHops(d, nid, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty keys = %+v %v", empty, err)
	}
}

func TestVerifyReportsUnattributedWithoutDrift(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.Exec(`INSERT INTO traffic_unattributed(hour, node_id, reason, up, down) VALUES ('2026-06-01T10', 1, 'unknown_key', 12, 0), ('2026-06-01T11', 2, 'no_hop_key', 1, 4)`); err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserDrift() != 0 {
		t.Fatalf("unattributed counted as drift: %+v", rep.Users)
	}
	if rep.UnattributedUp != 13 || rep.UnattributedDown != 4 || len(rep.Unattributed) != 2 {
		t.Fatalf("unattributed = %d/%d %+v", rep.UnattributedUp, rep.UnattributedDown, rep.Unattributed)
	}
	text := FormatTrafficVerify(rep)
	if !strings.Contains(text, "未归属流量 up=13 down=4") || !strings.Contains(text, "未归属 unknown_key up=12 down=0") || !strings.Contains(text, "边界小时说明") {
		t.Fatalf("report hid unattributed or the boundary note:\n%s", text)
	}
	n, err := FixUserTrafficCounters(d, rep)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("fix rewrote %d users", n)
	}
	var up int64
	if err := d.QueryRow(`SELECT COALESCE(SUM(up),0) FROM traffic_unattributed`).Scan(&up); err != nil {
		t.Fatal(err)
	}
	if up != 13 {
		t.Fatalf("fix cleared unattributed up to %d", up)
	}
}

func TestTrafficLedgerOnlyDefaultsOff(t *testing.T) {
	d := openTestDB(t)
	if TrafficLedgerOnly(d) {
		t.Fatal("missing setting must keep legacy writes on")
	}
	for _, v := range []string{"", "0", "false", "no"} {
		if err := SetSetting(d, "traffic_ledger_only", v); err != nil {
			t.Fatal(err)
		}
		if TrafficLedgerOnly(d) {
			t.Fatalf("%q enabled ledger-only", v)
		}
	}
	for _, v := range []string{"1", "true", "YES"} {
		if err := SetSetting(d, "traffic_ledger_only", v); err != nil {
			t.Fatal(err)
		}
		if !TrafficLedgerOnly(d) {
			t.Fatalf("%q did not enable ledger-only", v)
		}
	}
}

func TestBackfillExitBytesSummaryIsIdempotent(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET total_billed=7 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	// A fresh database already folded exit history in the migration, so the
	// column is gone and a later call must not invent a second lump.
	var exitCol int
	if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('rules') WHERE name='exit_bytes'`).Scan(&exitCol); err != nil {
		t.Fatal(err)
	}
	if exitCol != 0 {
		t.Fatal("exit_bytes column is still present")
	}
	n, err := BackfillExitBytesSummary(d)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("inserted %d after the column was gone", n)
	}
	var total int64
	if err := d.QueryRow(`SELECT total_billed FROM users WHERE id=?`, uid).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 7 {
		t.Fatalf("backfill moved total_billed to %d", total)
	}
	var rows int
	if err := d.QueryRow(`SELECT COUNT(*) FROM traffic WHERE user_id=?`, uid).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("backfill invented %d traffic rows", rows)
	}
}
