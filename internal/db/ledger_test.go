package db

import (
	"testing"
	"time"
)

func TestApplyLedgerLastHopAndLine(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET billing_rate=2, billing_rate_milli=2000, unidirectional=0, cycle_start=0 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	entry := createTestNode(t, d, "entry")
	exit := createTestNode(t, d, "exit")
	grantNode(t, d, uid, entry)
	if _, err := d.Exec(`INSERT INTO user_landing_exits(user_id, host, port, name, present) VALUES(?,?,?,?,1)`,
		uid, "10.0.0.9", 443, "exit"); err != nil {
		t.Fatal(err)
	}
	if err := InsertHopMap(d, HopMapEntry{
		NodeID: entry, HopKey: "entrykeyentrykey", Proto: "tcp", Port: 10000,
		HopID: 1, RuleID: 7, UserID: uid, ViaNodeID: entry, Position: 0, SegFirst: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := InsertHopMap(d, HopMapEntry{
		NodeID: exit, HopKey: "exitkeyexitkeyex", Proto: "tcp", Port: 10001,
		HopID: 2, RuleID: 7, UserID: uid, ViaNodeID: entry, ExitHost: "10.0.0.9", ExitPort: 443,
		IsLast: true, Position: 1,
	}); err != nil {
		t.Fatal(err)
	}

	hour, ts := LedgerHour(time.Now())
	res, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: entry, Hour: hour, HourTS: ts, Cum: true,
		Samples: []LedgerSample{{HopKey: "entrykeyentrykey", Proto: "tcp", Port: 10000, Up: 100, Down: 50}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.AcceptedUp != 100 || res.AcceptedDown != 50 {
		t.Fatalf("entry result = %+v", res)
	}
	_, err = ApplyLedger(d, ApplyLedgerInput{
		NodeID: exit, Hour: hour, HourTS: ts, Cum: true,
		Samples: []LedgerSample{{HopKey: "exitkeyexitkeyex", Proto: "tcp", Port: 10001, Up: 80, Down: 40}},
	})
	if err != nil {
		t.Fatal(err)
	}

	u, err := GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	// Last hop only, both directions, rate 2: (80+40)*2 = 240.
	if u.CycleBilled != 240 || u.TotalBilled != 240 {
		t.Fatalf("billed cycle=%d total=%d, want 240", u.CycleBilled, u.TotalBilled)
	}
	g, err := GetNodeGrant(d, uid, entry)
	if err != nil {
		t.Fatal(err)
	}
	// Line quota is the segment-first hop's own bytes, not the last hop.
	if g.CycleRaw != 150 {
		t.Fatalf("line cycle_raw = %d, want 150", g.CycleRaw)
	}
	var exitRaw int64
	if err := d.QueryRow(`SELECT cycle_raw FROM user_landing_exits WHERE user_id=?`, uid).Scan(&exitRaw); err != nil {
		t.Fatal(err)
	}
	if exitRaw != 120 {
		t.Fatalf("exit cycle_raw = %d, want 120", exitRaw)
	}
	var billed int64
	if err := d.QueryRow(`SELECT billed FROM traffic WHERE user_id=? AND rule_id=7`, uid).Scan(&billed); err != nil {
		t.Fatal(err)
	}
	if billed != 240 {
		t.Fatalf("ledger billed = %d", billed)
	}

	// The same cumulative totals bill nothing the second time.
	res, err = ApplyLedger(d, ApplyLedgerInput{
		NodeID: exit, Hour: hour, HourTS: ts, Cum: true,
		Samples: []LedgerSample{{HopKey: "exitkeyexitkeyex", Proto: "tcp", Port: 10001, Up: 80, Down: 40}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.AcceptedUp != 0 || res.AcceptedDown != 0 {
		t.Fatalf("resend accepted %+v", res)
	}
	u, _ = GetUserByID(d, uid)
	if u.CycleBilled != 240 {
		t.Fatalf("resend moved cycle_billed to %d", u.CycleBilled)
	}
}

func TestApplyLedgerUnknownKeyAndLateCycle(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	node := createTestNode(t, d, "n")
	future := time.Now().Add(48 * time.Hour).Unix()
	if _, err := d.Exec(`UPDATE users SET cycle_start=? WHERE id=?`, future, uid); err != nil {
		t.Fatal(err)
	}
	if err := InsertHopMap(d, HopMapEntry{
		NodeID: node, HopKey: "knownkeyknownkey", Proto: "tcp", Port: 1,
		HopID: 1, RuleID: 3, UserID: uid, ViaNodeID: node, IsLast: true, SegFirst: true, Position: 0,
	}); err != nil {
		t.Fatal(err)
	}
	hour, ts := LedgerHour(time.Now())
	res, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: node, Hour: hour, HourTS: ts, Cum: true,
		Samples: []LedgerSample{
			{HopKey: "knownkeyknownkey", Up: 10, Down: 0},
			{HopKey: "missingmissingmis", Up: 7, Down: 1},
			{HopKey: "", Up: 3, Down: 0},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.UnattributedUp != 10 || res.UnattributedDown != 1 || res.AcceptedUp != 10 {
		t.Fatalf("result = %+v", res)
	}
	u, _ := GetUserByID(d, uid)
	if u.CycleBilled != 0 {
		t.Fatalf("late batch entered the new cycle: %d", u.CycleBilled)
	}
	if u.TotalBilled != 10 {
		t.Fatalf("total_billed = %d, want 10", u.TotalBilled)
	}
}

func TestApplyLedgerOneWayIsUplinkOnly(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	node := createTestNode(t, d, "n")
	if err := InsertHopMap(d, HopMapEntry{
		NodeID: node, HopKey: "onewayonewayonew", Proto: "tcp", Port: 1,
		HopID: 1, RuleID: 4, UserID: uid, IsLast: true, OneWay: true, Position: 0,
	}); err != nil {
		t.Fatal(err)
	}
	hour, ts := LedgerHour(time.Now())
	if _, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: node, Hour: hour, HourTS: ts,
		Samples: []LedgerSample{{HopKey: "onewayonewayonew", Up: 30, Down: 70}},
	}); err != nil {
		t.Fatal(err)
	}
	u, _ := GetUserByID(d, uid)
	if u.CycleBilled != 30 {
		t.Fatalf("one-way billed %d, want uplink 30", u.CycleBilled)
	}
	var up, down int64
	if err := d.QueryRow(`SELECT up, down FROM traffic WHERE user_id=?`, uid).Scan(&up, &down); err != nil {
		t.Fatal(err)
	}
	if up != 30 || down != 70 {
		t.Fatalf("raw ledger up=%d down=%d", up, down)
	}
}
