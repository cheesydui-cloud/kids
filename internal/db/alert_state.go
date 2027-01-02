package db

import (
	"database/sql"
	"strings"
	"time"
)

// Alert state persistence (v0.26.8, batch A item 3). Alert and engine
// latches that used to live only in process memory — segment degradation
// alert progress, auto-switch group suppression, unattributed-traffic and
// traffic-pack alert levels — are stored here so a panel restart does not
// re-fire an alert for an incident that is still ongoing. Writes happen
// only on state change; reads happen at startup.

// GetAlertState returns the stored value for key, or "" when absent.
func GetAlertState(d *sql.DB, key string) (string, error) {
	var v string
	err := d.QueryRow(`SELECT value FROM alert_state WHERE key=?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetAlertState upserts one state value.
func SetAlertState(d DBTX, key, value string) error {
	_, err := d.Exec(`INSERT INTO alert_state(key, value, updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, value, time.Now().Unix())
	return err
}

// DeleteAlertState removes one state row (a segment/group that is gone).
func DeleteAlertState(d DBTX, key string) error {
	_, err := d.Exec(`DELETE FROM alert_state WHERE key=?`, key)
	return err
}

// ListAlertStates returns every state row whose key starts with prefix.
func ListAlertStates(d *sql.DB, prefix string) (map[string]string, error) {
	rows, err := d.Query(`SELECT key, value FROM alert_state WHERE key LIKE ? ESCAPE '\'`,
		strings.ReplaceAll(prefix, "%", `\%`)+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// DailyReport is one stored admin daily report.
type DailyReport struct {
	ID        int64  `json:"id"`
	Day       string `json:"day"`
	CreatedAt int64  `json:"created_at"`
	Sent      bool   `json:"sent"`
	Channel   string `json:"channel"`
	Body      string `json:"body"`
}

// SaveDailyReport stores one produced report; sent records whether a push
// channel actually accepted it.
func SaveDailyReport(d DBTX, day string, createdAt int64, sent bool, channel, body string) (int64, error) {
	s := 0
	if sent {
		s = 1
	}
	res, err := d.Exec(`INSERT INTO daily_reports(day, created_at, sent, channel, body) VALUES(?,?,?,?,?)`,
		day, createdAt, s, channel, body)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListDailyReports returns the newest reports first.
func ListDailyReports(d *sql.DB, limit int) ([]DailyReport, error) {
	if limit <= 0 || limit > 90 {
		limit = 30
	}
	rows, err := d.Query(`SELECT id, day, created_at, sent, channel, body FROM daily_reports ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DailyReport{}
	for rows.Next() {
		var r DailyReport
		var sent int
		if err := rows.Scan(&r.ID, &r.Day, &r.CreatedAt, &sent, &r.Channel, &r.Body); err != nil {
			return nil, err
		}
		r.Sent = sent == 1
		out = append(out, r)
	}
	return out, rows.Err()
}
