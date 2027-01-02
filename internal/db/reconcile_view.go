package db

import (
	"database/sql"
	"time"
)

// HourKeyOf formats t as the panel business-time hour bucket used by the
// traffic ledgers (YYYY-MM-DDTHH, Asia/Shanghai).
func HourKeyOf(t time.Time) string { return hourKey(t) }

// BusinessLocation is the panel's business timezone (Asia/Shanghai).
func BusinessLocation() *time.Location { return panelBusinessLocation }

// PackCycleStart returns the start of the current traffic-pack cycle for
// a reset day of month (1-31; 0 = the 1st), in business time. A reset day
// past the month's end clamps to that month's last day.
func PackCycleStart(resetDay int, now time.Time) time.Time {
	loc := panelBusinessLocation
	n := now.In(loc)
	day := resetDay
	if day <= 0 {
		day = 1
	}
	start := time.Date(n.Year(), n.Month(), clampDay(n.Year(), n.Month(), day), 0, 0, 0, 0, loc)
	if n.Before(start) {
		prev := n.AddDate(0, -1, 0)
		start = time.Date(prev.Year(), prev.Month(), clampDay(prev.Year(), prev.Month(), day), 0, 0, 0, 0, loc)
	}
	return start
}

func clampDay(year int, month time.Month, day int) int {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > last {
		return last
	}
	return day
}

// Node reconciliation view data (v0.26.8, batch A item 1). READ-ONLY:
// these queries only read the three existing ledgers — traffic_node
// (physical, every hop), traffic (billing, last hop only, billed after
// rate), traffic_unattributed (bytes no hop identity claimed) — plus the
// frozen hop_map identities. Nothing here writes or re-attributes a byte.

// ReconReason is one unattributed reason's byte total for a node.
type ReconReason struct {
	Reason string `json:"reason"`
	Bytes  int64  `json:"bytes"`
}

// ReconNodeRow is one node's three-ledger comparison for a period.
type ReconNodeRow struct {
	NodeID   int64         `json:"node_id"`
	NodeName string        `json:"node_name"`
	Physical int64         `json:"physical_bytes"` // traffic_node up+down
	Billed   int64         `json:"billed_bytes"`   // traffic.billed where this node is the last hop
	Diff     int64         `json:"diff_bytes"`     // physical - billed
	Unattr   int64         `json:"unattributed_bytes"`
	Reasons  []ReconReason `json:"reasons"`
	// FirstUnattrHour is the earliest hour bucket (panel business time)
	// this node ever recorded unattributed bytes in; "" when never.
	FirstUnattrHour string `json:"first_unattributed_hour"`
	// LastHourUnattr is the unattributed bytes in the most recent full
	// hour window the caller asked about (see ReconcileNodes).
	LastHourUnattr int64 `json:"last_hour_unattributed_bytes"`
	// Hop structure over the node's frozen hop identities: how many
	// distinct rules use this node as entry (position 0), as a middle
	// relay, and as the last hop. This is what explains the physical vs
	// billed difference: every hop adds physical bytes, only the last
	// hop bills.
	EntryHops int `json:"entry_hops"`
	RelayHops int `json:"relay_hops"`
	LastHops  int `json:"last_hops"`
}

// ReconcileNodes aggregates the three ledgers per node over the hour
// range [fromHour, toHour). lastHourFrom/lastHourTo bound the "recent
// growth" window for unattributed bytes. Nodes with no activity in any
// ledger are omitted unless they exist — every known node is returned so
// a quiet node still shows its (zero) row.
func ReconcileNodes(d *sql.DB, fromHour, toHour, lastHourFrom, lastHourTo string) ([]ReconNodeRow, error) {
	nodes, err := ListNodes(d)
	if err != nil {
		return nil, err
	}
	byID := map[int64]*ReconNodeRow{}
	order := []int64{}
	for _, n := range nodes {
		if n == nil || n.NodeType == "self" {
			continue
		}
		byID[n.ID] = &ReconNodeRow{NodeID: n.ID, NodeName: n.Name, Reasons: []ReconReason{}}
		order = append(order, n.ID)
	}
	// Physical bytes per node.
	rows, err := d.Query(`SELECT node_id, COALESCE(SUM(up+down),0) FROM traffic_node WHERE hour>=? AND hour<? GROUP BY node_id`, fromHour, toHour)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, v int64
		if err := rows.Scan(&id, &v); err != nil {
			rows.Close()
			return nil, err
		}
		if r := byID[id]; r != nil {
			r.Physical = v
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Billed bytes where this node is the chain's last hop. hop_map is
	// the frozen identity table: a rule's last-hop node is read from its
	// newest is_last identity row (a rule whose chain was re-pointed to
	// another node over time follows its newest identity).
	rows, err = d.Query(`SELECT hm.node_id, COALESCE(SUM(t.billed),0)
		FROM traffic t
		JOIN (SELECT rule_id, node_id FROM hop_map hm0 WHERE is_last=1
		      AND rowid = (SELECT MAX(rowid) FROM hop_map WHERE rule_id = hm0.rule_id AND is_last=1)) hm ON hm.rule_id = t.rule_id
		WHERE t.hour>=? AND t.hour<? AND t.hour<>?
		GROUP BY hm.node_id`, fromHour, toHour, exitBytesSummaryHour)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, v int64
		if err := rows.Scan(&id, &v); err != nil {
			rows.Close()
			return nil, err
		}
		if r := byID[id]; r != nil {
			r.Billed = v
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Unattributed bytes per node and reason.
	rows, err = d.Query(`SELECT node_id, reason, COALESCE(SUM(up+down),0) FROM traffic_unattributed WHERE hour>=? AND hour<? GROUP BY node_id, reason ORDER BY node_id, reason`, fromHour, toHour)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, v int64
		var reason string
		if err := rows.Scan(&id, &reason, &v); err != nil {
			rows.Close()
			return nil, err
		}
		if r := byID[id]; r != nil {
			r.Unattr += v
			r.Reasons = append(r.Reasons, ReconReason{Reason: reason, Bytes: v})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// First-ever unattributed hour per node (all time).
	rows, err = d.Query(`SELECT node_id, MIN(hour) FROM traffic_unattributed GROUP BY node_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var h sql.NullString
		if err := rows.Scan(&id, &h); err != nil {
			rows.Close()
			return nil, err
		}
		if r := byID[id]; r != nil && h.Valid {
			r.FirstUnattrHour = h.String
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Recent-window unattributed bytes per node.
	rows, err = d.Query(`SELECT node_id, COALESCE(SUM(up+down),0) FROM traffic_unattributed WHERE hour>=? AND hour<? GROUP BY node_id`, lastHourFrom, lastHourTo)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, v int64
		if err := rows.Scan(&id, &v); err != nil {
			rows.Close()
			return nil, err
		}
		if r := byID[id]; r != nil {
			r.LastHourUnattr = v
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Hop structure per node from frozen identities (distinct rules).
	rows, err = d.Query(`SELECT node_id,
		SUM(CASE WHEN position=0 THEN 1 ELSE 0 END),
		SUM(CASE WHEN position>0 AND is_last=0 THEN 1 ELSE 0 END),
		SUM(CASE WHEN is_last=1 THEN 1 ELSE 0 END)
		FROM (SELECT DISTINCT node_id, rule_id, position, is_last FROM hop_map)
		GROUP BY node_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var e, m, l int
		if err := rows.Scan(&id, &e, &m, &l); err != nil {
			rows.Close()
			return nil, err
		}
		if r := byID[id]; r != nil {
			r.EntryHops, r.RelayHops, r.LastHops = e, m, l
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ReconNodeRow, 0, len(order))
	for _, id := range order {
		r := byID[id]
		r.Diff = r.Physical - r.Billed
		out = append(out, *r)
	}
	return out, nil
}

// UnattrReasonsBetween returns one node's unattributed bytes by reason
// over [fromHour, toHour) — the detail behind one spike alert.
func UnattrReasonsBetween(d *sql.DB, nodeID int64, fromHour, toHour string) ([]ReconReason, error) {
	rows, err := d.Query(`SELECT reason, COALESCE(SUM(up+down),0) FROM traffic_unattributed WHERE node_id=? AND hour>=? AND hour<? GROUP BY reason ORDER BY reason`, nodeID, fromHour, toHour)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReconReason{}
	for rows.Next() {
		var r ReconReason
		if err := rows.Scan(&r.Reason, &r.Bytes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UserBilledBetween sums billed bytes per user over [fromHour, toHour)
// from the billing ledger. Used by the admin daily report's anomaly scan.
func UserBilledBetween(d *sql.DB, fromHour, toHour string) (map[int64]int64, error) {
	rows, err := d.Query(`SELECT user_id, COALESCE(SUM(billed),0) FROM traffic WHERE hour>=? AND hour<? AND hour<>? GROUP BY user_id`, fromHour, toHour, exitBytesSummaryHour)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, v int64
		if err := rows.Scan(&id, &v); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}
