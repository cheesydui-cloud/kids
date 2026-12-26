package db

import (
	"database/sql"
	"testing"
)

func TestHopMapKeepsOldKeyOnEdit(t *testing.T) {
	d := openTestDB(t)
	n := createTestNode(t, d, "edge")
	if err := UpdateNodeRelayHost(d, n, "1.1.1.1"); err != nil {
		t.Fatal(err)
	}
	uid := createTestUser(t, d)
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	rl := &Rule{NodeID: n, OwnerID: sql.NullInt64{Int64: uid, Valid: true}, Name: "r", Proto: "tcp", ExitHost: "203.0.113.8", ExitPort: 443}
	id, err := CreateRule(tx, rl)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	rl.ID = id
	if _, _, _, err = RegenerateRule(tx, rl, []HopInput{{NodeID: n}}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	hops, err := ListRuleHops(d, id)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := hops[0].HopKey
	if n, err := CountHopMap(d, id); err != nil || n != 1 {
		t.Fatalf("hop_map count = %d err=%v", n, err)
	}

	tx, err = d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	rl.ExitHost = "203.0.113.9"
	if _, _, _, err = RegenerateRule(tx, rl, []HopInput{{NodeID: n}}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n, err := CountHopMap(d, id); err != nil || n != 2 {
		t.Fatalf("after edit hop_map count = %d err=%v, want 2", n, err)
	}
	got, err := LookupHopMaps(d, n, []string{oldKey})
	if err != nil {
		t.Fatal(err)
	}
	e := got[oldKey]
	if e == nil || e.UserID != uid || e.ExitHost != "203.0.113.8" || !e.IsLast || e.ViaNodeID != n {
		t.Fatalf("frozen old key = %+v", e)
	}

	if _, err := DeleteRule(d, id); err != nil {
		t.Fatal(err)
	}
	if n, err := CountHopMap(d, id); err != nil || n != 2 {
		t.Fatalf("delete dropped hop_map, count=%d err=%v", n, err)
	}
}

func TestHopMapSkipsEmptyKey(t *testing.T) {
	d := openTestDB(t)
	if err := InsertHopMap(d, HopMapEntry{NodeID: 1, HopKey: "", RuleID: 1}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM hop_map`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("empty key was stored, count=%d", n)
	}
}
