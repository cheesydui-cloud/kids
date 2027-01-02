package db

import (
	"testing"
	"time"
)

func TestMonthlyAnchorAndWindow(t *testing.T) {
	loc := panelBusinessLocation
	cases := []struct {
		year  int
		month time.Month
		day   int
		want  time.Time
	}{
		{2026, time.February, 31, time.Date(2026, 2, 28, 0, 0, 0, 0, loc)},
		{2024, time.February, 29, time.Date(2024, 2, 29, 0, 0, 0, 0, loc)},
		{2026, time.April, 31, time.Date(2026, 4, 30, 0, 0, 0, 0, loc)},
		{2026, time.December, 15, time.Date(2026, 12, 15, 0, 0, 0, 0, loc)},
		{2026, time.December, 1, time.Date(2026, 12, 1, 0, 0, 0, 0, loc)},
	}
	for _, tc := range cases {
		got := monthlyAnchor(tc.year, tc.month, tc.day, loc)
		if got != tc.want.Unix() {
			t.Fatalf("anchor %d-%02d day %d = %d, want %s", tc.year, tc.month, tc.day, got, tc.want)
		}
	}
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, loc)
	if monthlyWindowStart(now, 1) != time.Date(2026, 12, 1, 0, 0, 0, 0, loc).Unix() {
		t.Fatal("day 1 on the 1st is today")
	}
	if monthlyWindowStart(now, 15) != time.Date(2026, 11, 15, 0, 0, 0, 0, loc).Unix() {
		t.Fatal("day 15 has not arrived, window is last month")
	}
	if monthlyWindowStart(now, 31) != time.Date(2026, 11, 30, 0, 0, 0, 0, loc).Unix() {
		t.Fatal("day 31 means the previous month's last day")
	}
	exact := time.Date(2026, 12, 15, 0, 0, 0, 0, loc)
	if monthlyWindowStart(exact, 15) != exact.Unix() {
		t.Fatal("exactly on the anchor stays in this window")
	}
}

func TestMonthlyResetDayWinsAndSnapshotsBoundary(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	now := time.Now().In(panelBusinessLocation)
	hour, _ := LedgerHour(now)
	prevHour, _ := LedgerHour(now.Add(-2 * time.Hour))
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES (?,?,7,1,1,2)`, prevHour, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES (?,?,7,10,20,30)`, hour, uid); err != nil {
		t.Fatal(err)
	}
	// N-day has not elapsed. The monthly day still wins, and last=0 is before
	// this month's anchor.
	if _, err := d.Exec(`UPDATE users SET traffic_reset_days=30, traffic_reset_day=1, created_at=?, last_traffic_reset_at=0, cycle_billed=32, total_billed=32 WHERE id=?`, now.Unix(), uid); err != nil {
		t.Fatal(err)
	}
	u, err := GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	reset, err := CheckAndResetTrafficCycle(d, u)
	if err != nil {
		t.Fatal(err)
	}
	if !reset {
		t.Fatal("monthly day must reset even when the rolling window has not elapsed")
	}
	var boundaryHour string
	var up, down, billed, cycle, total int64
	if err := d.QueryRow(`SELECT cycle_boundary_hour, cycle_boundary_up, cycle_boundary_down, cycle_boundary_billed, cycle_billed, total_billed FROM users WHERE id=?`, uid).Scan(&boundaryHour, &up, &down, &billed, &cycle, &total); err != nil {
		t.Fatal(err)
	}
	if boundaryHour != hour || up != 10 || down != 20 || billed != 30 {
		t.Fatalf("boundary %s %d/%d/%d, want %s 10/20/30", boundaryHour, up, down, billed, hour)
	}
	if cycle != 0 || total != 32 {
		t.Fatalf("cycle=%d total=%d, want cycle cleared and lifetime kept", cycle, total)
	}
	u, _ = GetUserByID(d, uid)
	again, err := CheckAndResetTrafficCycle(d, u)
	if err != nil {
		t.Fatal(err)
	}
	if again {
		t.Fatal("second check in the same window must not reset")
	}

	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES (?,?,8,4,1,5)`, hour, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE users SET cycle_billed=5, total_billed=37 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserDrift() != 0 {
		t.Fatalf("boundary hour counted as drift: %+v", rep.Users)
	}
	if _, err := d.Exec(`UPDATE users SET cycle_billed=35 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	rep, err = VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserDrift() != 1 || rep.Users[0].RecomputedCycleBilled != 5 {
		t.Fatalf("pre-reset bytes must stay out of the cycle: %+v", rep.Users)
	}
}

// TestCycleResetStaleSecondRunKeepsNewCycle (audit C-5): a second,
// late reset driven by a STALE user snapshot (read before the first
// reset committed, exactly what the 60s enforcer or a counter batch can
// hold) must be a no-op. Before the fix the reset trusted the stale
// snapshot, re-ran its unconditional UPDATE and zeroed traffic that had
// already been accounted into the new cycle.
func TestCycleResetStaleSecondRunKeepsNewCycle(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	now := time.Now().In(panelBusinessLocation)
	if _, err := d.Exec(`UPDATE users SET traffic_reset_days=30, traffic_reset_day=1, created_at=?, last_traffic_reset_at=0, cycle_billed=32, total_billed=32 WHERE id=?`, now.Unix(), uid); err != nil {
		t.Fatal(err)
	}
	u, err := GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	stale := *u // snapshot taken before the first reset commits
	reset, err := CheckAndResetTrafficCycle(d, u)
	if err != nil {
		t.Fatal(err)
	}
	if !reset {
		t.Fatal("first reset must fire")
	}
	var cycleStart int64
	if err := d.QueryRow(`SELECT cycle_start FROM users WHERE id=?`, uid).Scan(&cycleStart); err != nil {
		t.Fatal(err)
	}
	// New-cycle traffic lands after the reset.
	if _, err := d.Exec(`UPDATE users SET cycle_billed=5, total_billed=37 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	again, err := CheckAndResetTrafficCycle(d, &stale)
	if err != nil {
		t.Fatal(err)
	}
	if again {
		t.Fatal("stale second reset must be a no-op")
	}
	var cycle, total, start int64
	if err := d.QueryRow(`SELECT cycle_billed, total_billed, cycle_start FROM users WHERE id=?`, uid).Scan(&cycle, &total, &start); err != nil {
		t.Fatal(err)
	}
	if cycle != 5 || total != 37 {
		t.Fatalf("new cycle wiped by stale reset: cycle=%d total=%d, want 5/37", cycle, total)
	}
	if start != cycleStart {
		t.Fatalf("cycle_start moved by stale reset: %d, want %d", start, cycleStart)
	}
}

func TestMonthlyResetAlreadyDoneThisWindow(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	now := time.Now().In(panelBusinessLocation)
	window := monthlyWindowStart(now, 15)
	if _, err := d.Exec(`UPDATE users SET traffic_reset_day=15, traffic_reset_days=0, last_traffic_reset_at=? WHERE id=?`, window, uid); err != nil {
		t.Fatal(err)
	}
	u, _ := GetUserByID(d, uid)
	reset, err := CheckAndResetTrafficCycle(d, u)
	if err != nil {
		t.Fatal(err)
	}
	if reset {
		t.Fatal("last reset on the window anchor must not fire again")
	}
	if _, err := d.Exec(`UPDATE users SET last_traffic_reset_at=? WHERE id=?`, window-1, uid); err != nil {
		t.Fatal(err)
	}
	u, _ = GetUserByID(d, uid)
	reset, err = CheckAndResetTrafficCycle(d, u)
	if err != nil {
		t.Fatal(err)
	}
	if !reset {
		t.Fatal("a reset before the window anchor must fire")
	}
}

func TestFillRuleTrafficCycleDirections(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "n")
	res, err := d.Exec(`INSERT INTO rules(node_id, owner_id, name, proto, exit_host, exit_port, created_at) VALUES (?,?, 'r', 'tcp', '1.1.1.1', 443, 1)`, nid, uid)
	if err != nil {
		t.Fatal(err)
	}
	rid, _ := res.LastInsertId()
	cycleStart := time.Date(2026, 6, 1, 10, 30, 0, 0, panelBusinessLocation).Unix()
	if _, err := d.Exec(`UPDATE users SET cycle_start=? WHERE id=?`, cycleStart, uid); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		hour string
		up   int
		down int
	}{
		{"2026-06-01T09", 1, 2},
		{"2026-06-01T10", 4, 5},
		{"1970-01-01T00", 9, 9},
	}
	for _, row := range rows {
		if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES (?,?,?,?,?,0)`, row.hour, uid, rid, row.up, row.down); err != nil {
			t.Fatal(err)
		}
	}
	rules, err := ListRulesByUser(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if err := FillRuleTraffic(d, rules); err != nil {
		t.Fatal(err)
	}
	if len(rules) != 1 {
		t.Fatalf("rules = %d", len(rules))
	}
	r := rules[0]
	if r.UpBytes != 5 || r.DownBytes != 7 {
		t.Fatalf("lifetime up=%d down=%d, want 5/7", r.UpBytes, r.DownBytes)
	}
	if r.CycleUpBytes != 4 || r.CycleDownBytes != 5 {
		t.Fatalf("cycle up=%d down=%d, want the boundary hour 4/5", r.CycleUpBytes, r.CycleDownBytes)
	}
}

func TestAttachTrafficDisplaySubtractsBoundaryHour(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	cycleStart := time.Date(2026, 6, 1, 10, 30, 0, 0, panelBusinessLocation).Unix()
	if _, err := d.Exec(`UPDATE users SET cycle_start=?, cycle_boundary_hour=?, cycle_boundary_up=10, cycle_boundary_down=20 WHERE id=?`, cycleStart, "2026-06-01T10", uid); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		hour string
		up   int
		down int
	}{
		{"2026-06-01T09", 1, 2},
		{"2026-06-01T10", 14, 25},
		{"2026-06-01T11", 3, 4},
		{"1970-01-01T00", 9, 9},
	}
	for _, row := range rows {
		if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES (?,?,1,?,?,0)`, row.hour, uid, row.up, row.down); err != nil {
			t.Fatal(err)
		}
	}
	u, err := GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if u.TrafficUpBytes != 7 || u.TrafficDownBytes != 9 {
		t.Fatalf("cycle up=%d down=%d, want 7/9 after subtracting the snapshot", u.TrafficUpBytes, u.TrafficDownBytes)
	}
	if u.TotalTrafficUpBytes != 18 || u.TotalTrafficDownBytes != 31 {
		t.Fatalf("lifetime up=%d down=%d, want 18/31", u.TotalTrafficUpBytes, u.TotalTrafficDownBytes)
	}
}

func TestAttachTrafficDisplayKeepsOverlappingHourOutWithoutSnapshot(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	cycleStart := time.Date(2026, 6, 1, 10, 30, 0, 0, panelBusinessLocation).Unix()
	if _, err := d.Exec(`UPDATE users SET cycle_start=?, cycle_boundary_hour='' WHERE id=?`, cycleStart, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-06-01T10', ?, 1, 14, 25, 0)`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES ('2026-06-01T11', ?, 1, 3, 4, 0)`, uid); err != nil {
		t.Fatal(err)
	}
	u, err := GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if u.TrafficUpBytes != 3 || u.TrafficDownBytes != 4 {
		t.Fatalf("cycle up=%d down=%d, want only the later hour 3/4", u.TrafficUpBytes, u.TrafficDownBytes)
	}
}
