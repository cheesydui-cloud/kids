package db

// M6 (v0.26.3 batch 1a): CleanupHistory must also drop seg_quality rows
// that no longer correspond to any live segment or exit: rows whose
// endpoint node was deleted, and exit-leg rows whose target no remaining
// rule exits to. Live rows must survive.

import (
	"testing"
	"time"
)

func TestCleanupHistoryRemovesOrphanSegQuality(t *testing.T) {
	d := openTestDB(t)
	n1 := createTestNode(t, d, "seg-node-1")
	n2 := createTestNode(t, d, "seg-node-2")
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, panelBusinessLocation)

	res, err := d.Exec(`INSERT INTO rules(node_id, name, proto, exit_host, exit_port, created_at)
		VALUES (?,?,?,?,?,?)`, n1, "seg-rule", "tcp", "9.9.9.9", 8443, now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	rid, _ := res.LastInsertId()
	if _, err := d.Exec(`INSERT INTO rule_hops(rule_id, position, node_id, proto, listen_port, target_host, target_port)
		VALUES (?,?,?,?,?,?,?)`, rid, 0, n1, "tcp", 24101, "9.9.9.9", 8443); err != nil {
		t.Fatal(err)
	}

	insert := func(from, to int64, target string) {
		t.Helper()
		if _, err := d.Exec(`INSERT INTO seg_quality(from_node_id, to_node_id, target, samples) VALUES (?,?,?,1)`,
			from, to, target); err != nil {
			t.Fatal(err)
		}
	}
	insert(n1, n2, "")            // live node pair: keep
	insert(99991, n2, "")         // from-node deleted: drop
	insert(n1, 99992, "")         // to-node deleted: drop
	insert(n1, 0, "9.9.9.9:8443") // live exit leg: keep
	insert(n1, 0, "8.8.8.8:53")   // exit no rule uses anymore: drop

	if err := CleanupHistory(d, RetentionPolicy{SegQualityHistDays: 2, SwitchLogDays: 180}, now); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := d.QueryRow(`SELECT COUNT(*) FROM seg_quality`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("seg_quality rows after cleanup = %d, want 2 (live pair + live exit leg)", count)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM seg_quality WHERE to_node_id=0 AND target='9.9.9.9:8443'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("live exit-leg rows = %d, want 1", count)
	}
}
