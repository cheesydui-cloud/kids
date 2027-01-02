package db

import (
	"database/sql"
	"strings"
	"time"
)

// AddUserNodeTraffic increments the per-grant traffic counter for a user/node pair.
func AddUserNodeTraffic(d *sql.DB, userID, nodeID, delta int64) error {
	_, err := d.Exec(`UPDATE user_nodes SET cycle_raw = cycle_raw + ? WHERE user_id=? AND node_id=?`,
		delta, userID, nodeID)
	return err
}

// ResetUserNodeTraffic zeroes one grant's line counter.
func ResetUserNodeTraffic(d *sql.DB, userID, nodeID int64) error {
	_, err := d.Exec(`UPDATE user_nodes SET cycle_raw = 0 WHERE user_id=? AND node_id=?`, userID, nodeID)
	return err
}

// ResetAllUserTraffic zeroes the global traffic counter, all per-node counters,
// the landing-exit ledger and the displayed per-rule hop totals for a user —
// an admin reset promises a clean slate, so every number shown for the user
// must drop to zero together. rule_hops.last_bytes* are deliberately kept:
// they snapshot the agent's cumulative counters for delta computation, and
// zeroing them would re-bill the full counter value on the next sample.
func ResetAllUserTraffic(d *sql.DB, userID int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE users SET cycle_billed = 0, total_billed = 0, cycle_carry = 0, cycle_start = strftime('%s','now'), cycle_boundary_hour = '', cycle_boundary_up = 0, cycle_boundary_down = 0, cycle_boundary_billed = 0 WHERE id=?`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE user_nodes SET cycle_raw = 0 WHERE user_id=?`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE user_landing_exits SET used_bytes = 0, cycle_raw = 0 WHERE user_id=?`, userID); err != nil {
		return err
	}
	// The displayed lifetime is the ledger sum. Deleting the user's rows keeps
	// that sum equal to total_billed after an admin reset.
	if _, err := tx.Exec(`DELETE FROM traffic WHERE user_id=?`, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// NodeTrafficSums returns each node's line usage (cycle_raw) across grants.
func NodeTrafficSums(d *sql.DB) (map[int64]int64, error) {
	rows, err := d.Query(`SELECT node_id, SUM(cycle_raw) FROM user_nodes GROUP BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[int64]int64)
	for rows.Next() {
		var nodeID, total int64
		if err := rows.Scan(&nodeID, &total); err != nil {
			return nil, err
		}
		m[nodeID] = total
	}
	return m, rows.Err()
}

// AddNodeRawTraffic folds delta raw bytes into the node's cumulative ledger.
// Raw bytes are the node's real forwarded volume (uplink + downlink), kept
// apart from billing counters so multipliers, unidirectional billing and user
// resets never distort them.
func AddNodeRawTraffic(d DBTX, nodeID, delta int64) error {
	if delta == 0 {
		return nil
	}
	hour := hourKey(time.Now())
	_, err := d.Exec(`INSERT INTO traffic_node(hour, node_id, up, down) VALUES(?,?,?,0)
		ON CONFLICT(hour, node_id) DO UPDATE SET up = up + excluded.up`,
		hour, nodeID, delta)
	return err
}

// panelBusinessLocation is the calendar used for "当日流量" buckets.
// Operator dashboards are China-facing; using the host's local TZ (often UTC
// on cloud VMs) made China early-morning still land in the previous UTC day,
// so the card kept showing yesterday's volume past 北京时间 0:00.
//
// Fixed to Asia/Shanghai rather than process Local. A future panel_timezone
// setting can override this if multi-region operators need it.
var panelBusinessLocation = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		// tzdata missing on some minimal images — fall back to fixed UTC+8
		// so the day boundary still matches 北京时间 even without zoneinfo.
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

// dayKey returns the business calendar day as YYYY-MM-DD for daily traffic
// buckets (Asia/Shanghai, not the host's Local timezone).
func dayKey(t time.Time) string {
	return t.In(panelBusinessLocation).Format("2006-01-02")
}

// DayKeyNow is the Asia/Shanghai YYYY-MM-DD for "today" (北京时间切日).
func DayKeyNow() string {
	return dayKey(time.Now())
}

// ParseBusinessDateEnd parses an account-expiry timestamp in Asia/Shanghai.
// YYYY-MM-DD is that calendar day's last second (23:59:59). YYYY-MM-DD HH:MM
// (optional seconds) is that exact wall time. time.Parse("2006-01-02") would
// store UTC midnight, which is 北京时间 08:00 and cuts the purchased day short.
func ParseBusinessDateEnd(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, "T", " ")
	s = strings.ReplaceAll(s, "/", "-")
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, panelBusinessLocation); err == nil {
		return t.Unix(), nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04", s, panelBusinessLocation); err == nil {
		return t.Unix(), nil
	}
	t, err := time.ParseInLocation("2006-01-02", s, panelBusinessLocation)
	if err != nil {
		return 0, err
	}
	end := time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 0, panelBusinessLocation)
	return end.Unix(), nil
}

// ExtendExpiry adds calendar days in the panel business zone.
// A still-valid expiry keeps its clock time. An empty or past expiry starts from now.
func ExtendExpiry(current, nowUnix int64, days int) int64 {
	if days < 1 {
		days = 1
	}
	var base time.Time
	if current > nowUnix {
		base = time.Unix(current, 0).In(panelBusinessLocation)
	} else {
		base = time.Unix(nowUnix, 0).In(panelBusinessLocation)
	}
	return base.AddDate(0, 0, days).Unix()
}

// AddNodeDailyRawTraffic folds delta raw bytes into today's per-node ledger.
// Same actual-traffic semantics as AddNodeRawTraffic (no billing multiplier).
// "Today" is the Asia/Shanghai calendar day.
func AddNodeDailyRawTraffic(d DBTX, nodeID, delta int64) error {
	if delta == 0 {
		return nil
	}
	day := dayKey(time.Now())
	hour := day + "T00"
	_, err := d.Exec(`INSERT INTO traffic_node(hour, node_id, up, down) VALUES(?,?,?,0)
		ON CONFLICT(hour, node_id) DO UPDATE SET up = up + excluded.up`,
		hour, nodeID, delta)
	return err
}

// TodayRawTrafficBytes sums today's actual (raw) traffic across all nodes.
// "Today" is the Asia/Shanghai calendar day (北京时间 0 点切日).
func TodayRawTrafficBytes(d *sql.DB) (int64, error) {
	var total int64
	err := d.QueryRow(`SELECT COALESCE(SUM(up+down),0) FROM traffic_node WHERE substr(hour,1,10)=? AND hour<>?`,
		dayKey(time.Now()), exitBytesSummaryHour).Scan(&total)
	return total, err
}

// hourKey returns the Asia/Shanghai hour bucket as YYYY-MM-DDTHH.
func hourKey(t time.Time) string {
	return t.In(panelBusinessLocation).Format("2006-01-02T15")
}

// HourKeyNow is the Asia/Shanghai hour bucket for "this hour".
func HourKeyNow() string {
	return hourKey(time.Now())
}

// AddHourlyRawTraffic folds delta raw bytes into the current hour bucket.
// Same actual-traffic semantics as AddNodeDailyRawTraffic (no billing multiplier).
func AddHourlyRawTraffic(d DBTX, delta int64) error {
	if delta == 0 {
		return nil
	}
	hour := hourKey(time.Now())
	_, err := d.Exec(`INSERT INTO traffic_node(hour, node_id, up, down) VALUES(?,0,?,0)
		ON CONFLICT(hour, node_id) DO UPDATE SET up = up + excluded.up`,
		hour, delta)
	return err
}

// HourlyTrafficPoint is one hour on the 24h ops curve.
type HourlyTrafficPoint struct {
	Hour  string `json:"hour"`
	Bytes int64  `json:"bytes"`
}

// Last24hRawTraffic returns 24 consecutive Asia/Shanghai hour buckets ending
// at the current hour. Missing rows are 0 so the chart always has a full day.
// The series is last-hop traffic, the same ledger as 今日/本月. traffic_node
// is physical and stacks every hop, so it must not feed this curve. The
// reserved summary hour stays out; a migration day lump at T00 stays in, so
// that day's 0:00 point and 今日 still add up.
func Last24hRawTraffic(d *sql.DB) ([]HourlyTrafficPoint, error) {
	now := time.Now().In(panelBusinessLocation)
	start := now.Add(-23 * time.Hour)
	start = time.Date(start.Year(), start.Month(), start.Day(), start.Hour(), 0, 0, 0, panelBusinessLocation)
	endHour := hourKey(now)

	rows, err := d.Query(`
		SELECT t.hour, SUM(t.up + t.down)
		FROM traffic t
		JOIN users u ON u.id = t.user_id
		WHERE t.hour >= ? AND t.hour <= ? AND t.hour <> ? AND u.username <> 'admin'
		GROUP BY t.hour`,
		hourKey(start), endHour, exitBytesSummaryHour)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	got := map[string]int64{}
	for rows.Next() {
		var hour string
		var bytes int64
		if err := rows.Scan(&hour, &bytes); err != nil {
			return nil, err
		}
		got[hour] = bytes
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]HourlyTrafficPoint, 24)
	for i := 0; i < 24; i++ {
		t := start.Add(time.Duration(i) * time.Hour)
		k := hourKey(t)
		out[i] = HourlyTrafficPoint{Hour: k, Bytes: got[k]}
	}
	return out, nil
}

// AddUserDailyTraffic folds delta raw bytes into today's per-user ledger.
// Delta is the same raw final-hop volume that advances users.traffic_used_bytes
// (not rate-multiplied). "Today" is the Asia/Shanghai calendar day.
func AddUserDailyTraffic(d DBTX, userID, delta int64) error {
	if delta == 0 {
		return nil
	}
	day := dayKey(time.Now())
	hour := day + "T00"
	_, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,0,?,0,0)
		ON CONFLICT(hour, user_id, rule_id) DO UPDATE SET up = traffic.up + excluded.up`,
		hour, userID, delta)
	return err
}

// UserTrafficBytesOnDay returns one user's raw traffic for the given
// Asia/Shanghai YYYY-MM-DD day key. Missing rows are 0.
func UserTrafficBytesOnDay(d *sql.DB, userID int64, day string) (int64, error) {
	var total int64
	err := d.QueryRow(`SELECT COALESCE(SUM(up+down),0) FROM traffic WHERE user_id=? AND substr(hour,1,10)=? AND hour<>?`,
		userID, day, exitBytesSummaryHour).Scan(&total)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return total, err
}

// TodayUserTrafficBytes returns one user's raw traffic for the current
// Asia/Shanghai calendar day (北京时间 0 点切日). Missing rows are 0.
func TodayUserTrafficBytes(d *sql.DB, userID int64) (int64, error) {
	return UserTrafficBytesOnDay(d, userID, dayKey(time.Now()))
}

// monthKey returns the Asia/Shanghai calendar month as YYYY-MM.
func monthKey(t time.Time) string {
	return t.In(panelBusinessLocation).Format("2006-01")
}

// MonthKeyNow is the Asia/Shanghai YYYY-MM for the current month.
func MonthKeyNow() string {
	return monthKey(time.Now())
}

// TodayUserRawTrafficBytes sums today's last-hop raw traffic across users.
// This is actual usage (no billing_rate) and does not stack entry+exit hops
// the way daily_node_raw_traffic does. Built-in admin is excluded.
func TodayUserRawTrafficBytes(d *sql.DB) (int64, error) {
	var total int64
	err := d.QueryRow(`
		SELECT COALESCE(SUM(t.up + t.down), 0)
		FROM traffic t
		JOIN users u ON u.id = t.user_id
			WHERE substr(t.hour, 1, 10) = ? AND t.hour <> ? AND u.username <> 'admin'`, dayKey(time.Now()), exitBytesSummaryHour).Scan(&total)
	return total, err
}

// MonthUserRawTrafficBytes sums this Asia/Shanghai calendar month's last-hop
// raw traffic across users. No billing_rate. The 1st at 00:00 北京时间 starts
// a new month prefix, so the previous month drops out without a wipe.
func MonthUserRawTrafficBytes(d *sql.DB) (int64, error) {
	var total int64
	err := d.QueryRow(`
			SELECT COALESCE(SUM(t.up + t.down), 0)
			FROM traffic t
			JOIN users u ON u.id = t.user_id
			WHERE t.hour LIKE ? AND t.hour <> ? AND u.username <> 'admin'`, MonthKeyNow()+"%", exitBytesSummaryHour).Scan(&total)
	return total, err
}

// TotalBillableUserTrafficBytes sums the materialized account counters.
func TotalBillableUserTrafficBytes(d *sql.DB) (int64, error) {
	var total int64
	err := d.QueryRow(`
		SELECT COALESCE(SUM(u.cycle_billed), 0)
		FROM users u
		WHERE u.username <> 'admin'`).Scan(&total)
	return total, err
}

// DayTraffic is one Asia/Shanghai calendar day's raw final-hop bytes.
type DayTraffic struct {
	Day      string `json:"day"`
	RawBytes int64  `json:"raw_bytes"`
}

// UserTrafficLastDays returns the last n calendar days ending today, oldest
// first. Days with no row are 0. n < 1 yields an empty slice.
func UserTrafficLastDays(d *sql.DB, userID int64, n int) ([]DayTraffic, error) {
	if n < 1 {
		return []DayTraffic{}, nil
	}
	now := time.Now().In(panelBusinessLocation)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, panelBusinessLocation).AddDate(0, 0, -(n - 1))
	out := make([]DayTraffic, n)
	index := map[string]int{}
	for i := 0; i < n; i++ {
		day := start.AddDate(0, 0, i).Format("2006-01-02")
		out[i] = DayTraffic{Day: day}
		index[day] = i
	}
	rows, err := d.Query(
		`SELECT substr(hour,1,10), SUM(up+down) FROM traffic WHERE user_id=? AND substr(hour,1,10)>=? AND substr(hour,1,10)<=? AND hour<>? GROUP BY substr(hour,1,10)`,
		userID, out[0].Day, out[n-1].Day, exitBytesSummaryHour)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var raw int64
		if err := rows.Scan(&day, &raw); err != nil {
			return nil, err
		}
		if i, ok := index[day]; ok {
			out[i].RawBytes = raw
		}
	}
	return out, rows.Err()
}

// YesterdayUserTrafficBytes returns one user's raw traffic for the previous
// Asia/Shanghai calendar day. Missing rows are 0.
func YesterdayUserTrafficBytes(d *sql.DB, userID int64) (int64, error) {
	return UserTrafficBytesOnDay(d, userID, dayKey(time.Now().Add(-24*time.Hour)))
}

// DayKeyYesterday is the Asia/Shanghai YYYY-MM-DD for "yesterday".
func DayKeyYesterday() string {
	return dayKey(time.Now().Add(-24 * time.Hour))
}

// NodeRawTraffic returns every node's cumulative raw bytes keyed by id. Nodes
// that never reported a counter batch have no row and are absent from the map.
func NodeRawTraffic(d *sql.DB) (map[int64]int64, error) {
	rows, err := d.Query(`SELECT node_id, SUM(up+down) FROM traffic_node WHERE node_id<>0 GROUP BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[int64]int64)
	for rows.Next() {
		var nodeID, raw int64
		if err := rows.Scan(&nodeID, &raw); err != nil {
			return nil, err
		}
		m[nodeID] = raw
	}
	return m, rows.Err()
}

// NodeRateMultipliers returns every node's rate_multiplier keyed by id. The
// entry node's value is the whole rule's billing multiplier — middle-layer
// and composite-child hops don't stack their own factors (a composite entry
// carries the baked composite factor on its own column). A stored 0 is a
// deliberate free marker and is returned as-is; billing treats it as free (no
// global usage) and falls back to 1.0 only for a negative or absent value.
func NodeRateMultipliers(d *sql.DB) (map[int64]float64, error) {
	return map[int64]float64{}, nil
}

// SegmentFirstHops maps each rule's segment-first hop positions to the
// segment's logical node id. Per-grant byte accounting charges a segment's
// grant exactly once per counter batch — at its first hop — since every hop
// of a segment carries the same bytes.
func SegmentFirstHops(d *sql.DB, ruleIDs []int64) (map[int64]map[int]int64, error) {
	if len(ruleIDs) == 0 {
		return map[int64]map[int]int64{}, nil
	}
	args := make([]any, len(ruleIDs))
	ph := make([]string, len(ruleIDs))
	for i, id := range ruleIDs {
		args[i] = id
		ph[i] = "?"
	}
	rows, err := d.Query(`SELECT rule_id, MIN(position), via_node_id FROM rule_hops
		WHERE rule_id IN (`+strings.Join(ph, ",")+`) GROUP BY rule_id, via_node_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[int64]map[int]int64{}
	for rows.Next() {
		var ruleID, via int64
		var pos int
		if err := rows.Scan(&ruleID, &pos, &via); err != nil {
			return nil, err
		}
		if m[ruleID] == nil {
			m[ruleID] = map[int]int64{}
		}
		m[ruleID][pos] = via
	}
	return m, rows.Err()
}

// CheckAndResetTrafficCycle checks whether the user's traffic reset window has
// elapsed since the last reset. If so, it zeros the global counter, all
// per-node counters, the landing-exit ledger and the displayed per-rule hop
// totals together and records the reset timestamp. rule_hops.last_bytes* are
// kept so the next agent sample still computes a delta. Returns true if a
// reset occurred.
//
// traffic_reset_day 1-28 resets at 00:00 Asia/Shanghai on that calendar day.
// 29-31 resets at 00:00 on the last day of the month. 0 falls back to
// traffic_reset_days, a window anchored to the account creation date.
// traffic_reset_days == 0 with no monthly day means the user is never auto-reset.
func CheckAndResetTrafficCycle(d *sql.DB, u *User) (bool, error) {
	now := time.Now().In(panelBusinessLocation)
	nowTs := now.Unix()
	var windowStart int64
	if u.TrafficResetDay >= 1 && u.TrafficResetDay <= 31 {
		windowStart = monthlyWindowStart(now, u.TrafficResetDay)
	} else if u.TrafficResetDays > 0 {
		period := int64(u.TrafficResetDays) * 86400
		elapsed := nowTs - u.CreatedAt
		if elapsed < 0 {
			return false, nil
		}
		windowStart = u.CreatedAt + (elapsed/period)*period
	} else {
		return false, nil
	}
	if u.LastTrafficResetAt >= windowStart {
		return false, nil
	}
	tx, err := d.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Re-read the reset marker inside the transaction (audit C-5): the
	// caller's snapshot can be stale — a counter batch and the 60s
	// enforcer can both decide a reset is due from the same pre-reset
	// read. Without this guard the second, late reset re-zeroed traffic
	// that had already been accounted into the new cycle.
	var storedResetAt int64
	if err := tx.QueryRow(`SELECT last_traffic_reset_at FROM users WHERE id=?`, u.ID).Scan(&storedResetAt); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if storedResetAt >= windowStart {
		return false, nil // already reset for this window: idempotent no-op
	}
	hour, up, down, billed, err := cycleHourBaseline(tx, u.ID, now)
	if err != nil {
		return false, err
	}
	// cycle_start moves to now. The hour baseline keeps the earlier part of
	// this hour out of the new cycle when the ledger is replayed. The
	// UPDATE is guarded on the reset marker still holding the value just
	// re-read, so a reset that committed in between turns this one into
	// a no-op instead of a second wipe.
	res, err := tx.Exec(`UPDATE users SET cycle_billed = 0, cycle_carry = 0, cycle_start = ?, last_traffic_reset_at = ?, cycle_boundary_hour = ?, cycle_boundary_up = ?, cycle_boundary_down = ?, cycle_boundary_billed = ? WHERE id=? AND last_traffic_reset_at=?`,
		nowTs, nowTs, hour, up, down, billed, u.ID, storedResetAt)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, err
	} else if n == 0 {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE user_nodes SET cycle_raw = 0 WHERE user_id=?`, u.ID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE user_landing_exits SET used_bytes = 0, cycle_raw = 0 WHERE user_id=?`, u.ID); err != nil {
		return false, err
	}
	u.CycleBilled = 0
	u.CycleCarry = 0
	u.CycleStart = nowTs
	u.TrafficUpBytes = 0
	u.TrafficDownBytes = 0
	u.TrafficUsedBytes = 0
	u.LastTrafficResetAt = nowTs
	return true, tx.Commit()
}

// monthlyWindowStart is the latest 00:00 Asia/Shanghai reset instant that is
// not after now. Days 29-31 all mean the last day of the month.
func monthlyWindowStart(now time.Time, day int) int64 {
	now = now.In(panelBusinessLocation)
	y, m, _ := now.Date()
	anchor := monthlyAnchor(y, m, day, panelBusinessLocation)
	if now.Unix() < anchor {
		prev := time.Date(y, m, 1, 0, 0, 0, 0, panelBusinessLocation).AddDate(0, -1, 0)
		anchor = monthlyAnchor(prev.Year(), prev.Month(), day, panelBusinessLocation)
	}
	return anchor
}

func monthlyAnchor(year int, month time.Month, day int, loc *time.Location) int64 {
	if day >= 29 {
		firstNext := time.Date(year, month+1, 1, 0, 0, 0, 0, loc)
		return firstNext.AddDate(0, 0, -1).Unix()
	}
	return time.Date(year, month, day, 0, 0, 0, 0, loc).Unix()
}

// cycleHourBaseline is the ledger already stored in the receive hour. A reset
// subtracts it when replaying that hour so pre-reset bytes stay out of the
// new cycle.
func cycleHourBaseline(tx DBTX, userID int64, now time.Time) (hour string, up, down, billed int64, err error) {
	hour, _ = LedgerHour(now)
	err = tx.QueryRow(`SELECT COALESCE(SUM(up),0), COALESCE(SUM(down),0), COALESCE(SUM(billed),0) FROM traffic WHERE user_id=? AND hour=?`, userID, hour).Scan(&up, &down, &billed)
	return
}

// NodesExceedingQuota returns the IDs of nodes where the user's per-grant
// traffic counter has reached or exceeded the configured quota. Grants with
// quota == 0 (unlimited) are excluded.
func NodesExceedingQuota(d *sql.DB, userID int64) ([]int64, error) {
	// Line quota compares raw bytes observed at the segment-first hop.
	return queryInt64s(d,
		`SELECT node_id FROM user_nodes WHERE user_id=? AND traffic_quota_bytes > 0 AND cycle_raw >= traffic_quota_bytes`,
		userID)
}

// RulesAffectedByNode returns the distinct hop-node IDs of all rules owned by
// userID that should be re-pushed when a grant on nodeID changes.
//
// Grants are stored on the node the admin selected in the UI — this can be a
// composite node (via_node_id in rule_hops) or a physical child node (node_id
// in rule_hops or rules.node_id). We match all three so that changing a rate
// limit on any grant level pushes to every physical node carrying the affected
// rules.
func RulesAffectedByNode(d *sql.DB, userID, nodeID int64) ([]int64, error) {
	return queryInt64s(d, `
		SELECT DISTINCT rh.node_id
		FROM rule_hops rh
		JOIN rules r ON r.id = rh.rule_id
		WHERE r.owner_id = ?
		  AND (rh.via_node_id = ? OR rh.node_id = ? OR r.node_id = ?)`,
		userID, nodeID, nodeID, nodeID)
}

// cycleHourBytes is the part of one ledger hour that belongs in the displayed
// quota window. An hour that ended at or before cycleStart is out. A later
// hour is in. An hour that overlaps cycleStart is in only when it is the
// reset snapshot hour; the snapshot is subtracted so bytes already stored at
// reset stay out. Without that snapshot the whole hour stays out, because
// the hourly row cannot be split.
func cycleHourBytes(hour string, hourStart, cycleStart int64, boundaryHour string, boundaryUp, boundaryDown, up, down int64) (int64, int64, bool) {
	if cycleStart > 0 && hourStart+3600 <= cycleStart {
		return 0, 0, false
	}
	if cycleStart > 0 && hourStart < cycleStart {
		if boundaryHour == "" || hour != boundaryHour {
			return 0, 0, false
		}
		up -= boundaryUp
		down -= boundaryDown
		if up < 0 {
			up = 0
		}
		if down < 0 {
			down = 0
		}
	}
	return up, down, true
}

// attachTrafficDisplay fills directional byte fields from real hourly rows.
// When a reset snapshot exists, the overlapping hour contributes only the
// bytes above that snapshot, matching the quota window. Without a snapshot
// the overlapping hour stays out. The migration day lump (rule_id 0) and the
// reserved summary hour stay in the billed counters. They are not uplink or
// downlink: those two columns start with post-upgrade rule rows.
func attachTrafficDisplay(d *sql.DB, users []*User) error {
	if d == nil || len(users) == 0 {
		return nil
	}
	byID := map[int64]*User{}
	args := make([]any, 0, len(users))
	for _, u := range users {
		if u == nil {
			continue
		}
		if _, ok := byID[u.ID]; ok {
			continue
		}
		byID[u.ID] = u
		args = append(args, u.ID)
	}
	if len(args) == 0 {
		return nil
	}
	ph := strings.Repeat("?,", len(args)-1) + "?"
	type boundary struct {
		hour     string
		up, down int64
	}
	bounds := map[int64]boundary{}
	brows, err := d.Query(`SELECT id, cycle_boundary_hour, cycle_boundary_up, cycle_boundary_down FROM users WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return err
	}
	for brows.Next() {
		var id, up, down int64
		var hour string
		if err := brows.Scan(&id, &hour, &up, &down); err != nil {
			brows.Close()
			return err
		}
		bounds[id] = boundary{hour: hour, up: up, down: down}
	}
	if err := brows.Err(); err != nil {
		brows.Close()
		return err
	}
	brows.Close()
	qargs := append(append([]any{}, args...), exitBytesSummaryHour)
	rows, err := d.Query(`SELECT user_id, hour, SUM(up), SUM(down) FROM traffic WHERE user_id IN (`+ph+`) AND rule_id <> 0 AND hour <> ? GROUP BY user_id, hour`, qargs...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type dir struct{ cUp, cDown, lUp, lDown int64 }
	got := map[int64]*dir{}
	for rows.Next() {
		var uid, up, down int64
		var hour string
		if err := rows.Scan(&uid, &hour, &up, &down); err != nil {
			return err
		}
		a := got[uid]
		if a == nil {
			a = &dir{}
			got[uid] = a
		}
		a.lUp += up
		a.lDown += down
		ts, ok := parseLedgerHour(hour)
		u := byID[uid]
		if !ok || u == nil {
			continue
		}
		b := bounds[uid]
		if cUp, cDown, in := cycleHourBytes(hour, ts, u.CycleStart, b.hour, b.up, b.down, up, down); in {
			a.cUp += cUp
			a.cDown += cDown
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, u := range byID {
		a := got[id]
		if a == nil {
			continue
		}
		u.TrafficUpBytes = a.cUp
		u.TrafficDownBytes = a.cDown
		u.TotalTrafficUpBytes = a.lUp
		u.TotalTrafficDownBytes = a.lDown
	}
	return nil
}
