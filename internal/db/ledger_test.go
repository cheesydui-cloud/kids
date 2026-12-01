package db

import (
	"testing"
	"time"
)

func TestApplyLedgerLastHopAndLine(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET billing_rate_milli=2000, unidirectional=0, cycle_start=0 WHERE id=?`, uid); err != nil {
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
	// Cursors already sit at zero, so this sample is a real delta rather than
	// the first-sighting anchor.
	if err := UpsertCounterCursor(d, CounterCursor{NodeID: entry, HopKey: "entrykeyentrykey", Proto: "tcp", Port: 10000}); err != nil {
		t.Fatal(err)
	}
	if err := UpsertCounterCursor(d, CounterCursor{NodeID: exit, HopKey: "exitkeyexitkeyex", Proto: "tcp", Port: 10001}); err != nil {
		t.Fatal(err)
	}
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
	if len(res.TouchedUserIDs) != 1 || res.TouchedUserIDs[0] != uid {
		t.Fatalf("entry quota users = %v, want [%d]", res.TouchedUserIDs, uid)
	}
	exitRes, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: exit, Hour: hour, HourTS: ts, Cum: true,
		Samples: []LedgerSample{{HopKey: "exitkeyexitkeyex", Proto: "tcp", Port: 10001, Up: 80, Down: 40}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(exitRes.TouchedUserIDs) != 1 || exitRes.TouchedUserIDs[0] != uid {
		t.Fatalf("exit quota users = %v, want [%d]", exitRes.TouchedUserIDs, uid)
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
	if res.AcceptedUp != 0 || res.AcceptedDown != 0 || len(res.TouchedUserIDs) != 0 {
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
	// First sighting anchors. The empty hop key still has no cursor identity.
	if res.UnattributedUp != 3 || res.UnattributedDown != 0 || res.AcceptedUp != 0 {
		t.Fatalf("result = %+v, want empty-key 3 and anchors at 0", res)
	}
	u, _ := GetUserByID(d, uid)
	if u.CycleBilled != 0 {
		t.Fatalf("late batch entered the new cycle: %d", u.CycleBilled)
	}
	if u.TotalBilled != 0 {
		t.Fatalf("total_billed = %d, want 0 on the anchor", u.TotalBilled)
	}
	// The same kernel total must not be counted again.
	again, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: node, Hour: hour, HourTS: ts, Cum: true,
		Samples: []LedgerSample{{HopKey: "missingmissingmis", Up: 7, Down: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.UnattributedUp != 0 || again.UnattributedDown != 0 {
		t.Fatalf("replay of unknown cumulative = %+v, want zeros", again)
	}
	grown, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: node, Hour: hour, HourTS: ts, Cum: true,
		Samples: []LedgerSample{{HopKey: "missingmissingmis", Up: 10, Down: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if grown.UnattributedUp != 3 || grown.UnattributedDown != 0 || len(grown.TouchedUserIDs) != 0 {
		t.Fatalf("unknown growth = %+v, want up 3 and no quota user", grown)
	}
}

func TestApplyLedgerOneWayIsUplinkOnly(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	node := createTestNode(t, d, "n")
	if _, err := d.Exec(`UPDATE users SET unidirectional=1 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	if err := InsertHopMap(d, HopMapEntry{
		NodeID: node, HopKey: "onewayonewayonew", Proto: "tcp", Port: 1,
		HopID: 1, RuleID: 4, UserID: uid, IsLast: true, OneWay: false, Position: 0,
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

func TestApplyLedgerFirstCumulativeAnchors(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	node := createTestNode(t, d, "n")
	if err := InsertHopMap(d, HopMapEntry{
		NodeID: node, HopKey: "freshkeyfreshkey", Proto: "tcp", Port: 9,
		HopID: 1, RuleID: 8, UserID: uid, IsLast: true, Position: 0,
	}); err != nil {
		t.Fatal(err)
	}
	hour, hourTS := LedgerHour(time.Now())
	first, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: node, Hour: hour, HourTS: hourTS, SampleTS: hourTS + 1800, Cum: true,
		Samples: []LedgerSample{{HopKey: "freshkeyfreshkey", Up: 1_000_000, Down: 2_000_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.AcceptedUp != 0 || first.AcceptedDown != 0 {
		t.Fatalf("anchor billed %+v", first)
	}
	u, _ := GetUserByID(d, uid)
	if u.CycleBilled != 0 || u.TotalBilled != 0 {
		t.Fatalf("anchor moved counters cycle=%d total=%d", u.CycleBilled, u.TotalBilled)
	}
	second, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: node, Hour: hour, HourTS: hourTS, SampleTS: hourTS + 1800, Cum: true,
		Samples: []LedgerSample{{HopKey: "freshkeyfreshkey", Up: 1_000_040, Down: 2_000_010}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.AcceptedUp != 40 || second.AcceptedDown != 10 {
		t.Fatalf("delta = %+v", second)
	}
	u, _ = GetUserByID(d, uid)
	if u.CycleBilled != 50 || u.TotalBilled != 50 {
		t.Fatalf("billed cycle=%d total=%d", u.CycleBilled, u.TotalBilled)
	}
}

func TestApplyLedgerSampleTimeEntersNewCycle(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	node := createTestNode(t, d, "n")
	if err := InsertHopMap(d, HopMapEntry{
		NodeID: node, HopKey: "cycletimecycleti", Proto: "tcp", Port: 9,
		HopID: 1, RuleID: 9, UserID: uid, IsLast: true, Position: 0,
	}); err != nil {
		t.Fatal(err)
	}
	hour, hourTS := LedgerHour(time.Now())
	cycleStart := hourTS + 1800
	if _, err := d.Exec(`UPDATE users SET cycle_start=? WHERE id=?`, cycleStart, uid); err != nil {
		t.Fatal(err)
	}
	if err := UpsertCounterCursor(d, CounterCursor{NodeID: node, HopKey: "cycletimecycleti", Proto: "tcp", Port: 9}); err != nil {
		t.Fatal(err)
	}
	res, err := ApplyLedger(d, ApplyLedgerInput{
		NodeID: node, Hour: hour, HourTS: hourTS, SampleTS: cycleStart + 10,
		Samples: []LedgerSample{{HopKey: "cycletimecycleti", Up: 20, Down: 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.AcceptedUp != 20 {
		t.Fatalf("accepted %+v", res)
	}
	u, _ := GetUserByID(d, uid)
	if u.CycleBilled != 25 || u.TotalBilled != 25 {
		t.Fatalf("cycle=%d total=%d, want the sample after cycle_start", u.CycleBilled, u.TotalBilled)
	}
}
