package server

import (
	"sync/atomic"
	"testing"
	"time"

	"nft/internal/db"
	"nft/internal/wsproto"
)

// With the ledger switch on, a sample still moves cycle_billed and still
// notifies quota enforcement. The old raw columns stay where they were.
func TestLedgerOnlySkipsLegacyColumns(t *testing.T) {
	d := openDB(t)
	if err := db.SetSetting(d, "traffic_ledger_only", "true"); err != nil {
		t.Fatal(err)
	}
	uid, _ := loginAsUser(t, d, 10)
	n, _ := db.CreateNode(d, "e", "", "")
	_ = db.UpdateNodeRelayHost(d, n.ID, "1.1.1.1")
	_ = db.GrantNode(d, uid, n.ID, 5, 0)
	ruleID := createTestRuleDirectNode(t, d, uid, n.ID)
	port := getHopPort(t, d, ruleID, n.ID)
	var hopKey string
	if err := d.QueryRow(`SELECT hop_key FROM rule_hops WHERE rule_id=?`, ruleID).Scan(&hopKey); err != nil {
		t.Fatal(err)
	}
	if hopKey == "" {
		t.Fatal("rule hop has no hop_key")
	}

	var notified atomic.Int32
	hub := NewHub(d)
	hub.OnTrafficUpdate = func(userID, nodeID int64) {
		if userID == uid {
			notified.Add(1)
		}
	}
	if err := db.UpsertCounterCursor(d, db.CounterCursor{NodeID: n.ID, HopKey: hopKey, Proto: "tcp", Port: port}); err != nil {
		t.Fatal(err)
	}
	up, down := int64(100), int64(50)
	hub.applyCounters(n.ID, []wsproto.CounterSample{{
		Proto: "tcp", ListenPort: port, HopKey: hopKey, CumUp: &up, CumDown: &down,
	}})

	u, err := db.GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if u.CycleBilled != 150 || u.TotalBilled != 150 {
		t.Fatalf("cycle_billed=%d total_billed=%d, want 150", u.CycleBilled, u.TotalBilled)
	}
	// The displayed used and direction are the ledger, so they move with it.
	if u.TrafficUsedBytes != 150 || u.TrafficUpBytes != 100 || u.TrafficDownBytes != 50 {
		t.Fatalf("display used=%d up=%d down=%d, want 150/100/50", u.TrafficUsedBytes, u.TrafficUpBytes, u.TrafficDownBytes)
	}
	raw, err := db.NodeRawTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if raw[n.ID] != 150 {
		t.Fatalf("node raw = %d, want 150", raw[n.ID])
	}
	rep, err := db.VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserDrift() != 0 {
		t.Fatalf("ledger drift = %d %+v", rep.UserDrift(), rep.Users)
	}
	deadline := time.Now().Add(time.Second)
	for notified.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if notified.Load() == 0 {
		t.Fatal("quota callback did not run")
	}

	hub.applyCounters(n.ID, []wsproto.CounterSample{{
		Proto: "tcp", ListenPort: port, HopKey: hopKey, CumUp: &up, CumDown: &down,
	}})
	u, err = db.GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if u.CycleBilled != 150 || u.TrafficUsedBytes != 150 {
		t.Fatalf("replay cycle=%d used=%d", u.CycleBilled, u.TrafficUsedBytes)
	}
	rep, err = db.VerifyTraffic(d)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserDrift() != 0 {
		t.Fatalf("replay drift = %d %+v", rep.UserDrift(), rep.Users)
	}
}

// A rebuilt rule keeps the old hop_key in hop_map and bills it, while the live
// listen port has moved. Quota must still run. Matching the sample port against
// rule_hops used to skip the callback.
func TestQuotaNotifiesWhenHopKeyPortMisses(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 10)
	n, err := db.CreateNode(d, "moved-port", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateNodeRelayHost(d, n.ID, "1.1.1.1"); err != nil {
		t.Fatal(err)
	}
	if err := db.GrantNode(d, uid, n.ID, 5, 0); err != nil {
		t.Fatal(err)
	}
	ruleID := createTestRuleDirectNode(t, d, uid, n.ID)
	port := getHopPort(t, d, ruleID, n.ID)
	var hopKey string
	if err := d.QueryRow(`SELECT hop_key FROM rule_hops WHERE rule_id=?`, ruleID).Scan(&hopKey); err != nil {
		t.Fatal(err)
	}
	if hopKey == "" {
		t.Fatal("rule hop has no hop_key")
	}
	if err := db.UpsertCounterCursor(d, db.CounterCursor{NodeID: n.ID, HopKey: hopKey, Proto: "tcp", Port: port}); err != nil {
		t.Fatal(err)
	}

	var notified atomic.Int32
	hub := NewHub(d)
	hub.OnTrafficUpdate = func(userID, nodeID int64) {
		if userID == uid && nodeID == n.ID {
			notified.Add(1)
		}
	}
	up, down := int64(100), int64(40)
	hub.applyCounters(n.ID, []wsproto.CounterSample{{
		Proto: "tcp", ListenPort: port + 1, HopKey: hopKey, CumUp: &up, CumDown: &down,
	}})

	u, err := db.GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if u.CycleBilled != 140 {
		t.Fatalf("cycle_billed=%d, want 140 from the old hop_key", u.CycleBilled)
	}
	deadline := time.Now().Add(time.Second)
	for notified.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if notified.Load() != 1 {
		t.Fatalf("quota callback count = %d, want 1", notified.Load())
	}
}
