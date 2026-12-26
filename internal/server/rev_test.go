package server

import (
	"database/sql"
	"testing"

	"nft/internal/db"
	"nft/internal/nft"
)

func TestComputeRevIgnoresRename(t *testing.T) {
	base := []nft.Rule{{
		Proto: "tcp", SrcPort: 20000, DestIP: "10.0.0.2", DestPort: 20001,
		HopKey: "aaaaaaaaaaaaaaaa", RuleName: "alpha", OwnerName: "qqpw", RuleID: 7,
	}}
	renamed := []nft.Rule{{
		Proto: "tcp", SrcPort: 20000, DestIP: "10.0.0.2", DestPort: 20001,
		HopKey: "aaaaaaaaaaaaaaaa", RuleName: "beta", OwnerName: "other", RuleID: 99,
	}}
	if computeRev(base) != computeRev(renamed) {
		t.Fatal("rename must not change rev")
	}
}

func TestComputeRevTracksHopKey(t *testing.T) {
	base := []nft.Rule{{
		Proto: "tcp", SrcPort: 20000, DestIP: "10.0.0.2", DestPort: 20001,
		HopKey: "aaaaaaaaaaaaaaaa",
	}}
	swapped := []nft.Rule{{
		Proto: "tcp", SrcPort: 20000, DestIP: "10.0.0.2", DestPort: 20001,
		HopKey: "bbbbbbbbbbbbbbbb",
	}}
	if computeRev(base) == computeRev(swapped) {
		t.Fatal("hop_key change must change rev")
	}
	if computeRev(base) == computeRev([]nft.Rule{{
		Proto: "tcp", SrcPort: 20000, DestIP: "10.0.0.2", DestPort: 20001,
	}}) {
		t.Fatal("adding a hop_key must change rev")
	}
}

func TestBuildRulesCarriesHopKey(t *testing.T) {
	d := openDB(t)
	n, err := db.CreateNode(d, "hop1", "https://p", "tok")
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpdateNodeRelayHost(d, n.ID, "1.1.1.1")

	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	rl := &db.Rule{NodeID: n.ID, Name: "seed", Proto: "tcp", ExitHost: "203.0.113.2", ExitPort: 443}
	ruleID, err := db.CreateRule(tx, rl)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	rl.ID = ruleID
	if _, _, _, err = db.RegenerateRule(tx, rl, []db.HopInput{{NodeID: n.ID}}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	hops, err := db.ActiveRuleHopsForPush(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(hops) != 1 || len(hops[0].HopKey) != 16 {
		t.Fatalf("hop_key = %q", hops[0].HopKey)
	}
	rules := buildRules(d, hops)
	if len(rules) != 1 || rules[0].HopKey != hops[0].HopKey {
		t.Fatalf("pushed rule hop_key = %q, want %q", rules[0].HopKey, hops[0].HopKey)
	}
}

// Same content and the same hop_key still match, so a reconnect skips the push.
func TestReconcileSkipsUnchangedHopKey(t *testing.T) {
	_, hub, n := newHubTestServer(t)
	createStandaloneRuleHop(t, hub.DB, n.ID, "tcp", 0, "203.0.113.50", 9300, sql.NullInt64{})
	ruleHops, err := db.ActiveRuleHopsForPush(hub.DB, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	rules := buildRules(hub.DB, ruleHops)
	if rules[0].HopKey == "" {
		t.Fatal("reconcile fixture lost hop_key")
	}
	rev := computeRev(rules)
	if computeRev(buildRules(hub.DB, ruleHops)) != rev {
		t.Fatal("identical hop_key must keep the same rev")
	}
}
