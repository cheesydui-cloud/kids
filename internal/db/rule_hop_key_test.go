package db

import "testing"

// A rebuilt hop must not keep the identity of the hop it replaced. Counters
// are still sampled by proto/port, so a reused port would otherwise bill the
// new hop's bytes to the old one.
func TestRuleHopKeyRegeneratedOnEdit(t *testing.T) {
	d := openTestDB(t)
	nodeID := createTestNode(t, d, "hopkey")
	if err := UpdateNodeRelayHost(d, nodeID, "1.1.1.1"); err != nil {
		t.Fatal(err)
	}
	rule := &Rule{NodeID: nodeID, Name: "r", Proto: "tcp", ExitHost: "9.9.9.9", ExitPort: 80}
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := CreateRule(tx, rule)
	if err != nil {
		t.Fatal(err)
	}
	rule.ID = id
	if _, _, _, err := RegenerateRule(tx, rule, []HopInput{{NodeID: nodeID}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	first, err := ListRuleHops(d, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 {
		t.Fatalf("hops = %d, want 1", len(first))
	}
	oldKey := first[0].HopKey
	if len(oldKey) != 16 {
		t.Fatalf("hop_key = %q, want 16 hex chars", oldKey)
	}

	tx, err = d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := RegenerateRule(tx, rule, []HopInput{{NodeID: nodeID}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	second, err := ListRuleHops(d, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 1 {
		t.Fatalf("hops after edit = %d, want 1", len(second))
	}
	if second[0].HopKey == oldKey || len(second[0].HopKey) != 16 {
		t.Fatalf("regenerated hop_key = %q, old = %q", second[0].HopKey, oldKey)
	}
	var left int
	if err := d.QueryRow(`SELECT COUNT(*) FROM rule_hops WHERE hop_key = ?`, oldKey).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("old hop_key still on rule_hops, count = %d", left)
	}
}
