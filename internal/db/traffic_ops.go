package db

import (
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// exitBytesSummaryHour is a reserved ledger hour for the one-shot exit_bytes
// lump. It is not a real panel hour, so verify keeps it in the lifetime total
// and out of the current cycle.
const exitBytesSummaryHour = "1970-01-01T00"

// UniMigrationRow is one user who still has a rule on a one-way node while
// their own account is two-way. The report only prints; it does not change
// either unidirectional column.
type UniMigrationRow struct {
	UserID   int64
	Username string
	NodeID   int64
	NodeName string
}

// UnidirectionalMigrationReport lists those users. A later confirmation is a
// separate explicit write. This function does not perform it, and startup
// migrations must not either.
func UnidirectionalMigrationReport(d *sql.DB) ([]UniMigrationRow, error) {
	rows, err := d.Query(`
		SELECT DISTINCT u.id, u.username, n.id, n.name
		FROM hop_map h
		JOIN nodes n ON n.id = h.node_id
		JOIN users u ON u.id = h.user_id
		WHERE h.one_way = 1
		  AND COALESCE(u.unidirectional, 0) = 0
		  AND h.user_id != 0
		ORDER BY u.id, n.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UniMigrationRow
	for rows.Next() {
		var row UniMigrationRow
		if err := rows.Scan(&row.UserID, &row.Username, &row.NodeID, &row.NodeName); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if out == nil {
		out = []UniMigrationRow{}
	}
	return out, rows.Err()
}

// FormatUnidirectionalReport renders the print-only report.
func FormatUnidirectionalReport(rows []UniMigrationRow) string {
	if len(rows) == 0 {
		return "没有用户在单向节点上持有规则且自身未开单向。\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "用户\t用户名\t节点\t节点名\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "%d\t%s\t%d\t%s\n", row.UserID, row.Username, row.NodeID, row.NodeName)
	}
	return b.String()
}

// UserCounterCheck is one account's stored counters against a replay of traffic.
// Line and exit cycle_raw are not part of this check: the ledger does not
// record them in a way that can be rebuilt.
type UserCounterCheck struct {
	UserID                int64
	Username              string
	StoredCycleBilled     int64
	RecomputedCycleBilled int64
	StoredTotalBilled     int64
	RecomputedTotalBilled int64
	StoredCycleCarry      int64
	RecomputedCycleCarry  int64
}

// Drift is true when cycle_billed or total_billed disagree. Carry is advisory.
func (u UserCounterCheck) Drift() bool {
	return u.StoredCycleBilled != u.RecomputedCycleBilled ||
		u.StoredTotalBilled != u.RecomputedTotalBilled
}

// CarryNote is true when the replayed remainder disagrees with the stored one.
func (u UserCounterCheck) CarryNote() bool {
	return u.StoredCycleCarry != u.RecomputedCycleCarry
}

// StoredRawNote is a line or exit counter that verify lists and does not recompute.
type StoredRawNote struct {
	Kind     string // "line" or "exit"
	UserID   int64
	Username string
	NodeID   int64
	NodeName string
	Host     string
	Port     int
	CycleRaw int64
	Note     string
}

// UnattributedTotal is one reason's sum from traffic_unattributed.
// It is listed so a missing hop identity is visible. It is not drift and
// --fix does not write it.
type UnattributedTotal struct {
	Reason   string
	Up, Down int64
}

// TrafficVerifyReport is the drift report. UserDrift counts only the three
// user counters. Lines, exits, and unattributed bytes are listed so an
// operator can see them, and they are never drift and never written by --fix.
type TrafficVerifyReport struct {
	Users            []UserCounterCheck
	Lines            []StoredRawNote
	Exits            []StoredRawNote
	UnattributedUp   int64
	UnattributedDown int64
	Unattributed     []UnattributedTotal
}

// UserDrift is how many accounts disagree on cycle_billed or total_billed.
// cycle_carry is reported beside them and is not drift: a replay uses the
// current rate and the current one-way switch, while the stored remainder
// was frozen at write time.
func (r TrafficVerifyReport) UserDrift() int {
	n := 0
	for _, u := range r.Users {
		if u.Drift() {
			n++
		}
	}
	return n
}

// VerifyTraffic replays traffic into the user counters.
// cycle_billed and total_billed sum the stored billed column. The hour that
// contains cycle_start subtracts the baseline captured at reset, so bytes
// written before the reset stay out of the new cycle. cycle_carry is replayed
// with ChargeBilled from carry 0, using the user's current rate and current
// one-way flag. A carry mismatch is a note, not drift. Hours that do not
// parse, and the exit-bytes summary hour, stay in the lifetime total and out
// of the cycle.
func VerifyTraffic(d *sql.DB) (TrafficVerifyReport, error) {
	var rep TrafficVerifyReport
	users, err := d.Query(`
		SELECT u.id, u.username, u.unidirectional, u.billing_rate_milli, u.cycle_start,
		       u.cycle_billed, u.total_billed, u.cycle_carry,
		       u.cycle_boundary_hour, u.cycle_boundary_up, u.cycle_boundary_down, u.cycle_boundary_billed
		FROM users u
		WHERE u.cycle_billed != 0 OR u.total_billed != 0 OR u.cycle_carry != 0
		   OR u.id IN (SELECT user_id FROM traffic)
		ORDER BY u.id`)
	if err != nil {
		return rep, err
	}
	defer users.Close()
	type userRow struct {
		id, milli, cycleStart, cycleBilled, totalBilled, carry int64
		name                                                   string
		oneWay                                                 bool
		boundaryHour                                           string
		boundaryUp, boundaryDown, boundaryBilled               int64
	}
	var list []userRow
	for users.Next() {
		var u userRow
		var uni int
		if err := users.Scan(&u.id, &u.name, &uni, &u.milli, &u.cycleStart, &u.cycleBilled, &u.totalBilled, &u.carry, &u.boundaryHour, &u.boundaryUp, &u.boundaryDown, &u.boundaryBilled); err != nil {
			return rep, err
		}
		u.oneWay = uni == 1
		list = append(list, u)
	}
	if err := users.Err(); err != nil {
		return rep, err
	}

	trafficRows, err := d.Query(`
		SELECT user_id, hour, SUM(up), SUM(down), SUM(billed)
		FROM traffic
		GROUP BY user_id, hour
		ORDER BY user_id, hour`)
	if err != nil {
		return rep, err
	}
	defer trafficRows.Close()
	type hourRow struct {
		hour             string
		up, down, billed int64
	}
	byUser := map[int64][]hourRow{}
	for trafficRows.Next() {
		var uid int64
		var h hourRow
		if err := trafficRows.Scan(&uid, &h.hour, &h.up, &h.down, &h.billed); err != nil {
			return rep, err
		}
		byUser[uid] = append(byUser[uid], h)
	}
	if err := trafficRows.Err(); err != nil {
		return rep, err
	}

	for _, u := range list {
		check := UserCounterCheck{
			UserID: u.id, Username: u.name,
			StoredCycleBilled: u.cycleBilled,
			StoredTotalBilled: u.totalBilled,
			StoredCycleCarry:  u.carry,
		}
		var carry int64
		for _, h := range byUser[u.id] {
			check.RecomputedTotalBilled += h.billed
			ts, ok := parseLedgerHour(h.hour)
			if !ok {
				continue
			}
			up, down, billed := h.up, h.down, h.billed
			if h.hour == u.boundaryHour {
				up -= u.boundaryUp
				down -= u.boundaryDown
				billed -= u.boundaryBilled
				if up < 0 {
					up = 0
				}
				if down < 0 {
					down = 0
				}
				if billed < 0 {
					billed = 0
				}
			}
			// An hour that ended at or before cycle_start is the previous window.
			// The boundary hour itself overlaps the reset and is included after
			// the baseline subtraction above.
			if ts+3600 <= u.cycleStart {
				continue
			}
			check.RecomputedCycleBilled += billed
			chargeable := up + down
			if u.oneWay {
				chargeable = up
			}
			_, carry = ChargeBilled(chargeable, u.milli, carry)
		}
		check.RecomputedCycleCarry = carry
		rep.Users = append(rep.Users, check)
	}
	if rep.Users == nil {
		rep.Users = []UserCounterCheck{}
	}
	if err := loadUnattributed(&rep, d); err != nil {
		return rep, err
	}

	lines, err := d.Query(`
		SELECT un.user_id, u.username, un.node_id, n.name, un.cycle_raw
		FROM user_nodes un
		JOIN users u ON u.id = un.user_id
		JOIN nodes n ON n.id = un.node_id
		WHERE un.cycle_raw != 0 OR un.traffic_quota_bytes > 0
		ORDER BY un.user_id, un.node_id`)
	if err != nil {
		return rep, err
	}
	defer lines.Close()
	for lines.Next() {
		var n StoredRawNote
		n.Kind = "line"
		n.Note = "not recomputed"
		if err := lines.Scan(&n.UserID, &n.Username, &n.NodeID, &n.NodeName, &n.CycleRaw); err != nil {
			return rep, err
		}
		rep.Lines = append(rep.Lines, n)
	}
	if err := lines.Err(); err != nil {
		return rep, err
	}
	if rep.Lines == nil {
		rep.Lines = []StoredRawNote{}
	}

	exits, err := d.Query(`
		SELECT e.user_id, u.username, e.host, e.port, e.cycle_raw
		FROM user_landing_exits e
		JOIN users u ON u.id = e.user_id
		WHERE e.cycle_raw != 0 OR e.quota_bytes > 0
		ORDER BY e.user_id, e.host, e.port`)
	if err != nil {
		return rep, err
	}
	defer exits.Close()
	for exits.Next() {
		var n StoredRawNote
		n.Kind = "exit"
		n.Note = "not recomputed"
		if err := exits.Scan(&n.UserID, &n.Username, &n.Host, &n.Port, &n.CycleRaw); err != nil {
			return rep, err
		}
		rep.Exits = append(rep.Exits, n)
	}
	if err := exits.Err(); err != nil {
		return rep, err
	}
	if rep.Exits == nil {
		rep.Exits = []StoredRawNote{}
	}
	return rep, nil
}

// FixUserTrafficCounters writes the recomputed user counters. It does not
// touch line or exit cycle_raw, and it does not delete ledger rows.
func FixUserTrafficCounters(d *sql.DB, rep TrafficVerifyReport) (int, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := 0
	for _, u := range rep.Users {
		if !u.Drift() {
			continue
		}
		if _, err := tx.Exec(`UPDATE users SET cycle_billed=?, total_billed=?, cycle_carry=? WHERE id=?`,
			u.RecomputedCycleBilled, u.RecomputedTotalBilled, u.RecomputedCycleCarry, u.UserID); err != nil {
			return 0, err
		}
		n++
	}
	return n, tx.Commit()
}

// FormatTrafficVerify renders the drift report. Lines and exits say they were
// not recomputed so a nonzero stored value is not read as a failure.
func FormatTrafficVerify(rep TrafficVerifyReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "用户漂移 %d\n", rep.UserDrift())
	for _, u := range rep.Users {
		if !u.Drift() {
			continue
		}
		fmt.Fprintf(&b, "用户 %d %s cycle_billed %d→%d total_billed %d→%d cycle_carry %d→%d\n",
			u.UserID, u.Username,
			u.StoredCycleBilled, u.RecomputedCycleBilled,
			u.StoredTotalBilled, u.RecomputedTotalBilled,
			u.StoredCycleCarry, u.RecomputedCycleCarry)
	}
	notes := 0
	for _, u := range rep.Users {
		if u.CarryNote() {
			notes++
		}
	}
	fmt.Fprintf(&b, "carry 提示（不计入漂移） %d\n", notes)
	for _, u := range rep.Users {
		if !u.CarryNote() || u.Drift() {
			continue
		}
		fmt.Fprintf(&b, "用户 %d %s cycle_carry %d→%d（当前倍率与单向重放，仅提示）\n",
			u.UserID, u.Username, u.StoredCycleCarry, u.RecomputedCycleCarry)
	}
	fmt.Fprintf(&b, "线路（未重算，不计入漂移） %d\n", len(rep.Lines))
	for _, n := range rep.Lines {
		fmt.Fprintf(&b, "线路 用户 %d %s 节点 %d %s cycle_raw %d %s\n",
			n.UserID, n.Username, n.NodeID, n.NodeName, n.CycleRaw, n.Note)
	}
	fmt.Fprintf(&b, "出口（未重算，不计入漂移） %d\n", len(rep.Exits))
	for _, n := range rep.Exits {
		fmt.Fprintf(&b, "出口 用户 %d %s %s:%d cycle_raw %d %s\n",
			n.UserID, n.Username, n.Host, n.Port, n.CycleRaw, n.Note)
	}
	fmt.Fprintf(&b, "未归属流量 up=%d down=%d（不计入漂移）\n", rep.UnattributedUp, rep.UnattributedDown)
	for _, row := range rep.Unattributed {
		if row.Up == 0 && row.Down == 0 {
			continue
		}
		fmt.Fprintf(&b, "未归属 %s up=%d down=%d\n", row.Reason, row.Up, row.Down)
	}
	fmt.Fprintf(&b, "边界小时说明：重置那一小时用重置时的快照扣掉重置前已入账的部分。若一批的采样时间在重置之前、写入在快照之后，重放可能和配额差一截，不一定是账本坏了。\n")
	return b.String()
}

func loadUnattributed(rep *TrafficVerifyReport, d *sql.DB) error {
	rows, err := d.Query(`SELECT reason, COALESCE(SUM(up),0), COALESCE(SUM(down),0) FROM traffic_unattributed GROUP BY reason ORDER BY reason`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row UnattributedTotal
		if err := rows.Scan(&row.Reason, &row.Up, &row.Down); err != nil {
			return err
		}
		rep.UnattributedUp += row.Up
		rep.UnattributedDown += row.Down
		rep.Unattributed = append(rep.Unattributed, row)
	}
	if rep.Unattributed == nil {
		rep.Unattributed = []UnattributedTotal{}
	}
	return rows.Err()
}

// parseLedgerHour returns the unix start of a panel hour in Asia/Shanghai.
// The exit-bytes summary hour and anything that is not YYYY-MM-DDTHH are not
// cycle hours.
func parseLedgerHour(hour string) (int64, bool) {
	if hour == exitBytesSummaryHour {
		return 0, false
	}
	t, err := time.ParseInLocation("2006-01-02T15", hour, panelBusinessLocation)
	if err != nil {
		return 0, false
	}
	return t.Unix(), true
}

// ReconcileRow compares one hop's stored cursor with an optional kernel total.
// Status cursor_only means this process has no kernel snapshot and must not
// be read as a match. Nothing here writes the cursor.
type ReconcileRow struct {
	HopKey     string `json:"hop_key"`
	Status     string `json:"status"`
	CursorUp   int64  `json:"cursor_up"`
	CursorDown int64  `json:"cursor_down"`
	KernelUp   int64  `json:"kernel_up"`
	KernelDown int64  `json:"kernel_down"`
	DeltaUp    int64  `json:"delta_up"`
	DeltaDown  int64  `json:"delta_down"`
}

// KernelCounter is one hop's absolute kernel total from a live snapshot.
type KernelCounter struct {
	HopKey  string
	CumUp   int64
	CumDown int64
}

// ListCounterCursors returns every stored cursor for a node, ordered by hop key.
func ListCounterCursors(d *sql.DB, nodeID int64) ([]CounterCursor, error) {
	rows, err := d.Query(`SELECT hop_key, proto, port, cum_up, cum_down FROM counter_cursor WHERE node_id=? ORDER BY hop_key`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CounterCursor
	for rows.Next() {
		c := CounterCursor{NodeID: nodeID}
		if err := rows.Scan(&c.HopKey, &c.Proto, &c.Port, &c.CumUp, &c.CumDown); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if out == nil {
		out = []CounterCursor{}
	}
	return out, rows.Err()
}

// CursorOnlyReport lists stored cursors without claiming they match the kernel.
func CursorOnlyReport(cursors []CounterCursor) []ReconcileRow {
	out := make([]ReconcileRow, 0, len(cursors))
	for _, c := range cursors {
		out = append(out, ReconcileRow{
			HopKey: c.HopKey, Status: "cursor_only",
			CursorUp: c.CumUp, CursorDown: c.CumDown,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HopKey < out[j].HopKey })
	return out
}

// ReconcileAgainstCursor diffs a kernel snapshot against stored cursors.
// The cursor is not updated. A kernel total below the cursor is reported as
// differ, using the same reset rule as DiffCursor, so the delta is the new
// total rather than a negative number.
func ReconcileAgainstCursor(cursors []CounterCursor, kernel []KernelCounter) []ReconcileRow {
	byKey := map[string]CounterCursor{}
	for _, c := range cursors {
		byKey[c.HopKey] = c
	}
	seen := map[string]bool{}
	var out []ReconcileRow
	for _, k := range kernel {
		if k.HopKey == "" {
			continue
		}
		seen[k.HopKey] = true
		row := ReconcileRow{HopKey: k.HopKey, KernelUp: k.CumUp, KernelDown: k.CumDown}
		if c, ok := byKey[k.HopKey]; ok {
			row.CursorUp = c.CumUp
			row.CursorDown = c.CumDown
			delta := DiffCursor(&c, k.CumUp, k.CumDown)
			row.DeltaUp = delta.Up
			row.DeltaDown = delta.Down
			if delta.Up == 0 && delta.Down == 0 {
				row.Status = "match"
			} else {
				row.Status = "differ"
			}
		} else {
			delta := DiffCursor(nil, k.CumUp, k.CumDown)
			row.DeltaUp = delta.Up
			row.DeltaDown = delta.Down
			row.Status = "kernel_only"
		}
		out = append(out, row)
	}
	for _, c := range cursors {
		if seen[c.HopKey] {
			continue
		}
		out = append(out, ReconcileRow{
			HopKey: c.HopKey, Status: "cursor_only",
			CursorUp: c.CumUp, CursorDown: c.CumDown,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HopKey < out[j].HopKey })
	if out == nil {
		out = []ReconcileRow{}
	}
	return out
}

// FormatReconcile renders a cursor comparison. cursor_only rows have no kernel figures.
func FormatReconcile(rows []ReconcileRow, live bool) string {
	var b strings.Builder
	if !live {
		b.WriteString("内核快照需要已连接的面板。本次只列出已存储的游标，没有修改游标。\n")
	} else {
		b.WriteString("只读比对，没有修改游标。\n")
	}
	if len(rows) == 0 {
		b.WriteString("没有游标。\n")
		return b.String()
	}
	for _, row := range rows {
		if row.Status == "cursor_only" && !live {
			fmt.Fprintf(&b, "%s\tcursor_only\tcursor %d/%d\n", row.HopKey, row.CursorUp, row.CursorDown)
			continue
		}
		fmt.Fprintf(&b, "%s\t%s\tcursor %d/%d\tkernel %d/%d\tdelta %d/%d\n",
			row.HopKey, row.Status, row.CursorUp, row.CursorDown, row.KernelUp, row.KernelDown, row.DeltaUp, row.DeltaDown)
	}
	return b.String()
}

// FindNode resolves a numeric id or a unique node name.
func FindNode(d *sql.DB, idOrName string) (*Node, error) {
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" {
		return nil, fmt.Errorf("缺少节点")
	}
	if id, err := strconv.ParseInt(idOrName, 10, 64); err == nil {
		n, err := GetNode(d, id)
		if err == nil {
			return n, nil
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
	}
	rows, err := d.Query(`SELECT id FROM nodes WHERE name=? ORDER BY id`, idOrName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("节点不存在")
	}
	if len(ids) > 1 {
		return nil, fmt.Errorf("节点名不唯一，请用数字 id")
	}
	return GetNode(d, ids[0])
}

// ShadowUser is the old column figure next to the ledger counter for one user.
// Legacy is round(traffic_used_bytes * billing_rate). It is not the quota
// reader, which already returns cycle_billed. A gap here is expected while
// node one-way billing and rounding still differ, so it is only logged.
type ShadowUser struct {
	UserID      int64
	Legacy      int64
	CycleBilled int64
}

// ShadowUsersForHops loads that pair for users named by the given hop keys.
// An empty key list returns nothing. Missing users are skipped.
func ShadowUsersForHops(d *sql.DB, nodeID int64, hopKeys []string) ([]ShadowUser, error) {
	if len(hopKeys) == 0 {
		return nil, nil
	}
	q := `
		SELECT DISTINCT u.id, u.cycle_billed
		FROM hop_map h
		JOIN users u ON u.id = h.user_id
		WHERE h.node_id=? AND h.user_id != 0 AND h.hop_key IN (`
	args := make([]any, 0, len(hopKeys)+1)
	args = append(args, nodeID)
	for i, k := range hopKeys {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, k)
	}
	q += `) ORDER BY u.id`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShadowUser
	for rows.Next() {
		var u ShadowUser
		if err := rows.Scan(&u.UserID, &u.CycleBilled); err != nil {
			return nil, err
		}
		u.Legacy = u.CycleBilled
		out = append(out, u)
	}
	return out, rows.Err()
}

// TrafficLedgerOnly reports whether legacy column writes are switched off.
// A missing or empty setting keeps those writes on. "1", "true", and "yes"
// turn them off. The default is off so a panel that has not been told to
// switch still fills the old columns.
func TrafficLedgerOnly(d *sql.DB) bool {
	v, err := GetSetting(d, "traffic_ledger_only")
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// BackfillExitBytesSummary inserts one traffic row per user whose rules still
// hold exit_bytes. The row is a raw lump: rate history cannot be rebuilt, so
// billed equals the sum and downlink is zero. A user who already has the
// summary row is skipped. total_billed is left alone; verify --fix aligns it
// later. This does not drop exit_bytes or any other column, and it does not
// run on startup.
func BackfillExitBytesSummary(d *sql.DB) (int, error) {
	// The summary row is written by the migration that removes exit_bytes.
	// Calling this after that migration has nothing left to fold.
	var cols int
	if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('rules') WHERE name='exit_bytes'`).Scan(&cols); err != nil {
		return 0, err
	}
	if cols == 0 {
		return 0, nil
	}
	rows, err := d.Query(`
		SELECT owner_id, COALESCE(SUM(exit_bytes), 0)
		FROM rules
		WHERE owner_id IS NOT NULL
		GROUP BY owner_id
		HAVING COALESCE(SUM(exit_bytes), 0) > 0`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type lump struct {
		userID int64
		bytes  int64
	}
	var lumps []lump
	for rows.Next() {
		var l lump
		if err := rows.Scan(&l.userID, &l.bytes); err != nil {
			return 0, err
		}
		lumps = append(lumps, l)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	inserted := 0
	for _, l := range lumps {
		var exists int
		err := tx.QueryRow(`SELECT 1 FROM traffic WHERE hour=? AND user_id=? AND rule_id=0`, exitBytesSummaryHour, l.userID).Scan(&exists)
		if err == nil {
			continue
		}
		if err != sql.ErrNoRows {
			return 0, err
		}
		if err := AddTrafficLedger(tx, exitBytesSummaryHour, l.userID, 0, l.bytes, 0, l.bytes); err != nil {
			return 0, err
		}
		inserted++
	}
	return inserted, tx.Commit()
}
