package db

import (
	"database/sql"
	"fmt"
	"log"
	"time"
)

// RetentionPolicy controls only historical operational data. A value <= 0
// disables that class of cleanup. Core business tables and cumulative traffic
// ledgers are deliberately outside this policy.
type RetentionPolicy struct {
	AuditDays         int
	HourlyTrafficDays int
	DailyTrafficDays  int
	// SegQualityHistDays bounds the 5-minute segment-quality history used by
	// auto-switch scoring trends (design cap: never above 7 days).
	SegQualityHistDays int
	// SwitchLogDays bounds the line-group switch audit log.
	SwitchLogDays int
}

// CleanupHistory deletes rows older than the configured calendar cutoffs.
// Traffic day keys use Asia/Shanghai; hourly keys are YYYY-MM-DDTHH in the
// same location. The operation is idempotent and safe to run periodically.
func CleanupHistory(d *sql.DB, p RetentionPolicy, now time.Time) error {
	if d == nil {
		return fmt.Errorf("nil database")
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if p.AuditDays > 0 {
		cutoff := now.Unix() - int64(p.AuditDays)*86400
		if _, err := tx.Exec(`DELETE FROM audit_logs WHERE at < ?`, cutoff); err != nil {
			return fmt.Errorf("cleanup audit logs: %w", err)
		}
	}
	if p.SegQualityHistDays > 0 {
		days := p.SegQualityHistDays
		if days > 7 {
			days = 7 // hard cap from the auto-switch design; the history table is the one unbounded-growth risk
		}
		bucketCutoff := (now.Unix() - int64(days)*86400) / 300
		if _, err := tx.Exec(`DELETE FROM seg_quality_hist WHERE bucket < ?`, bucketCutoff); err != nil {
			return fmt.Errorf("cleanup seg quality history: %w", err)
		}
	}
	if p.SwitchLogDays > 0 {
		cutoff := now.Unix() - int64(p.SwitchLogDays)*86400
		if _, err := tx.Exec(`DELETE FROM chain_switch_log WHERE at < ?`, cutoff); err != nil {
			return fmt.Errorf("cleanup switch log: %w", err)
		}
	}
	// Orphan seg_quality rows (M6): the current-state table has no time
	// dimension, so age-based cleanup cannot apply — instead drop rows
	// that no longer correspond to any live segment or exit: either
	// endpoint node was deleted, or (exit legs) no remaining rule exits
	// to that target anymore. Node-pair rows whose nodes both still
	// exist are kept even when no rule currently deploys them: line
	// group candidates sample them too, and their physical expansion
	// is not expressible from the stored tables alone.
	if _, err := tx.Exec(`DELETE FROM seg_quality
		WHERE from_node_id NOT IN (SELECT id FROM nodes)
		   OR (to_node_id <> 0 AND to_node_id NOT IN (SELECT id FROM nodes))
		   OR (to_node_id = 0 AND NOT EXISTS (
		        SELECT 1 FROM rules r
		        WHERE seg_quality.target = r.exit_host || ':' || CAST(r.exit_port AS TEXT)
		           OR seg_quality.target = '[' || r.exit_host || ']:' || CAST(r.exit_port AS TEXT)))`); err != nil {
		return fmt.Errorf("cleanup orphan seg quality: %w", err)
	}
	if p.HourlyTrafficDays > 0 {
		cutoff := hourKey(now.Add(-time.Duration(p.HourlyTrafficDays) * 24 * time.Hour))
		// The reserved summary hour is a lifetime lump, not an hour of the chart.
		if _, err := tx.Exec(`DELETE FROM traffic WHERE hour < ? AND hour <> ?`, cutoff, exitBytesSummaryHour); err != nil {
			return fmt.Errorf("cleanup traffic ledger: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM traffic_node WHERE hour < ? AND hour <> ?`, cutoff, exitBytesSummaryHour); err != nil {
			return fmt.Errorf("cleanup node traffic ledger: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM traffic_unattributed WHERE hour < ? AND hour <> ?`, cutoff, exitBytesSummaryHour); err != nil {
			return fmt.Errorf("cleanup unattributed traffic: %w", err)
		}
	}
	return tx.Commit()
}

// StartHistoryCleanup runs one cleanup immediately and then once per day.
// The returned function is safe for the server shutdown path.
func StartHistoryCleanup(d *sql.DB, p RetentionPolicy) func() {
	if p.AuditDays <= 0 && p.HourlyTrafficDays <= 0 && p.DailyTrafficDays <= 0 &&
		p.SegQualityHistDays <= 0 && p.SwitchLogDays <= 0 {
		return func() {}
	}
	stop := make(chan struct{})
	run := func() {
		if err := CleanupHistory(d, p, time.Now()); err != nil {
			log.Printf("retention: %v", err)
		}
	}
	go func() {
		run()
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				run()
			}
		}
	}()
	return func() { close(stop) }
}
