package server

import (
	"testing"

	"nft/internal/db"
	"nft/internal/wsproto"
)

// TestCounterEpochsSettleInOrder (audit E1): the audit's exact losing
// scenario — kernel total reaches 100, the table flushes (epoch ends),
// the new epoch reports 7. Settled as two frames in order, the user is
// billed 40 (earlier) + 60 + 7 = 107. Folded into ONE batch — what the
// old daemon did by concatenating pending+fresh into a single frame —
// the 100 is replaced by the 7 and 60 bytes vanish (billed 47). The
// daemon now sends the epochs as separate frames and the reader
// settles each frame before the next arrives; the second half of this
// test pins the fold hazard itself so the reason for the split stays
// documented in executable form.
func TestCounterEpochsSettleInOrder(t *testing.T) {
	setup := func(t *testing.T) (*Hub, *agentConn, int64, string, int) {
		d := openDB(t)
		uid, _ := loginAsUser(t, d, 10)
		n, _ := db.CreateNode(d, "epoch-node", "", "")
		_ = db.UpdateNodeRelayHost(d, n.ID, "1.1.1.1")
		_ = db.GrantNode(d, uid, n.ID, 5, 0)
		ruleID := createTestRuleDirectNode(t, d, uid, n.ID)
		port := getHopPort(t, d, ruleID, n.ID)
		var hopKey string
		if err := d.QueryRow(`SELECT hop_key FROM rule_hops WHERE rule_id=?`, ruleID).Scan(&hopKey); err != nil {
			t.Fatal(err)
		}
		if err := db.UpsertCounterCursor(d, db.CounterCursor{NodeID: n.ID, HopKey: hopKey, Proto: "tcp", Port: port}); err != nil {
			t.Fatal(err)
		}
		hub := NewHub(d)
		ac := &agentConn{nodeID: n.ID, counterWake: make(chan struct{}, 1)}
		return hub, ac, uid, hopKey, port
	}
	cum := func(hopKey string, port int, up int64) []wsproto.CounterSample {
		return []wsproto.CounterSample{{Proto: "tcp", ListenPort: port, HopKey: hopKey, CumUp: &up, CumDown: i64p(0), BytesUp: up}}
	}
	billed := func(t *testing.T, hub *Hub, uid int64) int64 {
		u, err := db.GetUserByID(hub.DB, uid)
		if err != nil {
			t.Fatal(err)
		}
		return u.CycleBilled
	}

	t.Run("separate frames settle in order", func(t *testing.T) {
		hub, ac, uid, hopKey, port := setup(t)
		ac.enqueueCounters(cum(hopKey, port, 40))
		if err := hub.flushPendingCounters(ac); err != nil {
			t.Fatal(err)
		}
		ac.enqueueCounters(cum(hopKey, port, 100)) // epoch 1 final total
		if err := hub.flushPendingCounters(ac); err != nil {
			t.Fatal(err)
		}
		ac.enqueueCounters(cum(hopKey, port, 7)) // epoch 2 (post-flush)
		if err := hub.flushPendingCounters(ac); err != nil {
			t.Fatal(err)
		}
		if got := billed(t, hub, uid); got != 107 {
			t.Fatalf("billed = %d, want 107 (40 + 60 + 7)", got)
		}
	})

	t.Run("one folded frame loses the flushed epoch tail", func(t *testing.T) {
		hub, ac, uid, hopKey, port := setup(t)
		ac.enqueueCounters(cum(hopKey, port, 40))
		if err := hub.flushPendingCounters(ac); err != nil {
			t.Fatal(err)
		}
		// Both epochs in a single enqueue: the fold keeps only the
		// newest cumulative total. This is the pre-fix wire shape.
		both := append(cum(hopKey, port, 100), cum(hopKey, port, 7)...)
		ac.enqueueCounters(both)
		if err := hub.flushPendingCounters(ac); err != nil {
			t.Fatal(err)
		}
		if got := billed(t, hub, uid); got != 47 {
			t.Fatalf("billed = %d, want 47 (the fold hazard: 40 + 7, epoch tail lost)", got)
		}
	})
}

// TestCounterBatchRetrySlot (audit E2): a batch whose ledger write
// fails is parked and re-applied — in order, unfolded — once the
// database recovers, instead of being dropped after a log line.
func TestCounterBatchRetrySlot(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 10)
	n, _ := db.CreateNode(d, "retry-node", "", "")
	_ = db.UpdateNodeRelayHost(d, n.ID, "1.1.1.1")
	_ = db.GrantNode(d, uid, n.ID, 5, 0)
	ruleID := createTestRuleDirectNode(t, d, uid, n.ID)
	port := getHopPort(t, d, ruleID, n.ID)
	var hopKey string
	if err := d.QueryRow(`SELECT hop_key FROM rule_hops WHERE rule_id=?`, ruleID).Scan(&hopKey); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertCounterCursor(d, db.CounterCursor{NodeID: n.ID, HopKey: hopKey, Proto: "tcp", Port: port}); err != nil {
		t.Fatal(err)
	}
	hub := NewHub(d)
	ac := &agentConn{nodeID: n.ID, counterWake: make(chan struct{}, 1)}

	// Break the database: ledger writes fail while the handle is closed.
	up := int64(100)
	ac.enqueueCounters([]wsproto.CounterSample{{Proto: "tcp", ListenPort: port, HopKey: hopKey, CumUp: &up, CumDown: i64p(0), BytesUp: 100}})
	realDB := hub.DB
	closed := openDB(t)
	closed.Close()
	hub.DB = closed
	if err := hub.flushPendingCounters(ac); err == nil {
		t.Fatal("flush against a dead database must report an error")
	}
	if len(ac.counterRetry) != 1 {
		t.Fatalf("failed batch not parked in the retry slot: %+v", ac.counterRetry)
	}
	// A newer batch queues behind it and must not jump the order.
	up2 := int64(130)
	ac.enqueueCounters([]wsproto.CounterSample{{Proto: "tcp", ListenPort: port, HopKey: hopKey, CumUp: &up2, CumDown: i64p(0), BytesUp: 30}})

	// Database recovers: the parked batch applies first, then the newer.
	hub.DB = realDB
	if err := hub.flushPendingCounters(ac); err != nil {
		t.Fatal(err)
	}
	if len(ac.counterRetry) != 0 || len(ac.counterPending) != 0 {
		t.Fatalf("queues not drained: retry=%v pending=%v", ac.counterRetry, ac.counterPending)
	}
	u, err := db.GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if u.CycleBilled != 130 {
		t.Fatalf("billed = %d, want 130 (100 parked + 30 in order)", u.CycleBilled)
	}
}
