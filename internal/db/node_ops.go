package db

import (
	"database/sql"
	"strings"
)

// UpdateNodeOpsFields writes the admin-only operations metadata for one node:
// free-text remark, renewal date (unix seconds, 0 = none) and monthly cost in
// cents (0 = unset). Folder membership is handled by SetNodeFolder.
func UpdateNodeOpsFields(d *sql.DB, id int64, remark string, expiresAt, monthlyCostCents int64) error {
	if monthlyCostCents < 0 {
		monthlyCostCents = 0
	}
	if expiresAt < 0 {
		expiresAt = 0
	}
	_, err := d.Exec(`UPDATE nodes SET remark=?, expires_at=?, monthly_cost_cents=? WHERE id=?`,
		strings.TrimSpace(remark), expiresAt, monthlyCostCents, id)
	return err
}

// UpdateNodeTrafficPack writes the node's monthly traffic pack: size in
// bytes (0 = pack tracking off) and reset day of month (0 = calendar
// month, 1-31 otherwise; clamped to the month's last day when used).
func UpdateNodeTrafficPack(d *sql.DB, id int64, packBytes int64, resetDay int) error {
	if packBytes < 0 {
		packBytes = 0
	}
	if resetDay < 0 || resetDay > 31 {
		resetDay = 0
	}
	_, err := d.Exec(`UPDATE nodes SET traffic_pack_bytes=?, traffic_reset_day=? WHERE id=?`,
		packBytes, resetDay, id)
	return err
}

// NodePhysicalBetween sums one node's physical bytes (traffic_node,
// every hop) over the hour range [fromHour, toHour).
func NodePhysicalBetween(d *sql.DB, nodeID int64, fromHour, toHour string) (int64, error) {
	var total int64
	err := d.QueryRow(`SELECT COALESCE(SUM(up+down),0) FROM traffic_node WHERE node_id=? AND hour>=? AND hour<?`,
		nodeID, fromHour, toHour).Scan(&total)
	return total, err
}
