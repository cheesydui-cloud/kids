package db

import (
	"testing"
	"time"
)

func TestHopMapBackfillBillsOnlyTheDelta(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET unidirectional=1 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	entry := createTestNode(t, d, "entry")
	mid := createTestNode(t, d, "mid")
	res, err := d.Exec(`INSERT INTO rules(node_id, owner_id, name, proto, exit_host, exit_port, created_at) VALUES (?,?, 'chain', 'tcp', '9.9.9.9', 443, 1)`, entry, uid)
	if err != nil {
		t.Fatal(err)
	}
	rid, _ := res.LastInsertId()
	insertHop := func(pos int, node, via int64, port int, key string) {
		t.Helper()
		if _, err := d.Exec(`INSERT INTO rule_hops(rule_id, position, node_id, proto, listen_port, target_host, target_port, via_node_id, hop_key) VALUES (?,?,?,?,?,'9.9.9.9',443,?,?)`,
			rid, pos, node, "tcp", port, via, key); err != nil {
			t.Fatal(err)
		}
	}
	insertHop(0, entry, entry, 21001, "entrykeyentrykey")
	insertHop(1, mid, mid, 21002, "midkeymidkeymidke")
	emptyRule, err := d.Exec(`INSERT INTO rules(node_id, owner_id, name, proto, exit_host, exit_port, created_at) VALUES (?,?, 'empty', 'tcp', '8.8.8.8', 53, 1)`, entry, uid)
	if err != nil {
		t.Fatal(err)
	}
	emptyID, _ := emptyRule.LastInsertId()
	if _, err := d.Exec(`INSERT INTO rule_hops(rule_id, position, node_id, proto, listen_port, target_host, target_port, via_node_id, hop_key) VALUES (?,?,?,?,?,'8.8.8.8',53,?,?)`,
		emptyID, 0, entry, "tcp", 21003, entry, ""); err != nil {
		t.Fatal(err)
	}
	// A rebuild already froze this key. The backfill must not overwrite it.
	if err := InsertHopMap(d, HopMapEntry{
		NodeID: entry, HopKey: "entrykeyentrykey", Proto: "tcp", Port: 21001,
		RuleID: rid, UserID: 0, OneWay: false, Position: 0, SegFirst: true,
	}); err != nil {
		t.Fatal(err)
	}
	n, err := CountUnmappedHopKeys(d)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("unmapped = %d, want the mid hop only", n)
	}
	sqlBytes, err := migrations.ReadFile("migrations/0083_backfill_hop_map.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(string(sqlBytes)); err != nil {
		t.Fatal(err)
	}
	n, err = CountUnmappedHopKeys(d)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("unmapped after backfill = %d", n)
	}
	var indexes int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_traffic_user_hour','idx_traffic_rule_hour')`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if indexes != 2 {
		t.Fatalf("ledger indexes = %d", indexes)
	}

	var keptUser int64
	var keptOneWay int
	if err := d.QueryRow(`SELECT user_id, one_way FROM hop_map WHERE node_id=? AND hop_key=?`, entry, "entrykeyentrykey").Scan(&keptUser, &keptOneWay); err != nil {
		t.Fatal(err)
	}
	if keptUser != 0 || keptOneWay != 0 {
		t.Fatalf("existing row was overwritten: user=%d one_way=%d", keptUser, keptOneWay)
	}
	var isLast, segFirst, oneWay, exitPort int
	var userID int64
	var exitHost string
	if err := d.QueryRow(`SELECT user_id, exit_host, exit_port, is_last, seg_first, one_way FROM hop_map WHERE node_id=? AND hop_key=?`, mid, "midkeymidkeymidke").Scan(&userID, &exitHost, &exitPort, &isLast, &segFirst, &oneWay); err != nil {
		t.Fatal(err)
	}
	if userID != uid || exitHost != "9.9.9.9" || exitPort != 443 || isLast != 1 || segFirst != 1 || oneWay != 1 {
		t.Fatalf("mid hop user=%d exit=%s:%d last=%d seg=%d one_way=%d", userID, exitHost, exitPort, isLast, segFirst, oneWay)
	}
	var empty int
	if err := d.QueryRow(`SELECT COUNT(*) FROM hop_map WHERE hop_key=''`).Scan(&empty); err != nil {
		t.Fatal(err)
	}
	if empty != 0 {
		t.Fatal("empty hop key was frozen")
	}

	hour, hourTS := LedgerHour(time.Now())
	first, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: mid, Hour: hour, HourTS: hourTS, SampleTS: hourTS + 10, Cum: true,
		Samples: []LedgerSample{{HopKey: "midkeymidkeymidke", Proto: "tcp", Port: 21002, Up: 1_000_000, Down: 2_000_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.AcceptedUp != 0 || first.AcceptedDown != 0 {
		t.Fatalf("first sample after backfill billed %+v", first)
	}
	second, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: mid, Hour: hour, HourTS: hourTS, SampleTS: hourTS + 20, Cum: true,
		Samples: []LedgerSample{{HopKey: "midkeymidkeymidke", Proto: "tcp", Port: 21002, Up: 1_000_040, Down: 2_000_070}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.AcceptedUp != 40 || second.AcceptedDown != 70 {
		t.Fatalf("delta = %+v", second)
	}
	u, _ := GetUserByID(d, uid)
	if u.CycleBilled != 40 {
		t.Fatalf("one-way cycle_billed = %d, want uplink 40", u.CycleBilled)
	}
}
