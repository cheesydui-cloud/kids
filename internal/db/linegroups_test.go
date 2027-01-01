package db

import (
	"context"
	"testing"
	"time"
)

func TestLineGroupTablesExist(t *testing.T) {
	d := openTestDB(t)
	for _, tbl := range []string{"line_groups", "line_group_chains", "seg_quality", "seg_quality_hist", "chain_switch_log"} {
		var name string
		err := d.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name)
		if err != nil {
			t.Fatalf("table %s missing after migrations: %v", tbl, err)
		}
	}
}

func TestLineGroupCreateAndBadges(t *testing.T) {
	d := openTestDB(t)
	uid, err := CreateUser(d, "lg-owner", "x", "user")
	if err != nil {
		t.Fatal(err)
	}
	// Minimal rule row: line_groups references rules(id); insert directly.
	entry, err := CreateNode(d, "entry", "https://p", "t0")
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.Exec(`INSERT INTO rules(node_id, name, proto, exit_host, exit_port, via_node_ids, owner_id, created_at)
		VALUES (?, 'r1', 'tcp', '9.9.9.9', 8443, '[7]', ?, ?)`, entry.ID, uid, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	ruleID, _ := res.LastInsertId()

	chains := []struct {
		Name string
		Vias []int64
	}{{Name: "", Vias: []int64{7}}, {Name: "", Vias: []int64{8}}}
	var gid int64
	var ids []int64
	err = RunImmediateTx(context.Background(), d, func(tx DBTX) error {
		var err error
		gid, ids, err = CreateLineGroupWithChains(tx, ruleID, uid, "g1", chains, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := GetLineGroup(d, gid)
	if err != nil || g == nil {
		t.Fatalf("get group: %v", err)
	}
	if g.ActiveChain != ids[0] || g.Mode != "auto" || g.OwnerID != uid {
		t.Fatalf("group = %+v, want active=%d mode=auto owner=%d", g, ids[0], uid)
	}
	got, err := ListLineGroupChains(d, gid)
	if err != nil || len(got) != 2 {
		t.Fatalf("chains = %v, %v", got, err)
	}
	if !ViasEqual(got[1].ViaNodeIDs, []int64{8}) {
		t.Fatalf("chain vias roundtrip failed: %v", got[1].ViaNodeIDs)
	}
	badges, err := ListLineGroupBadges(d)
	if err != nil || len(badges) != 1 {
		t.Fatalf("badges = %v, %v", badges, err)
	}
	b := badges[0]
	if b.RuleID != ruleID || b.GroupID != gid || b.CandidateCount != 2 || b.ActiveGrade != "unknown" {
		t.Fatalf("badge = %+v", b)
	}
	// Score persistence feeds the badge grade.
	if err := UpdateChainScore(d, ids[0], intPtr(92), "smooth", false, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	badges, _ = ListLineGroupBadges(d)
	if badges[0].ActiveGrade != "smooth" {
		t.Fatalf("badge grade after score update = %q", badges[0].ActiveGrade)
	}
	// Rule delete cascades the group away (FK ON DELETE CASCADE).
	if _, err := d.Exec(`DELETE FROM rules WHERE id=?`, ruleID); err != nil {
		t.Fatal(err)
	}
	if g2, _ := GetLineGroup(d, gid); g2 != nil {
		t.Fatalf("group survived rule delete: %+v", g2)
	}
}

func intPtr(v int) *int { return &v }

func TestSegQualityUpsertAndHistMerge(t *testing.T) {
	d := openTestDB(t)
	q := &SegQuality{FromNodeID: 1, ToNodeID: 2, EwmaMs: 42, BaselineMs: 40, FailRate: 0.1, Samples: 5, LastOKAt: 100, LastProbeAt: 100}
	if err := UpsertSegQuality(d, q); err != nil {
		t.Fatal(err)
	}
	q.EwmaMs = 55
	q.Samples = 6
	if err := UpsertSegQuality(d, q); err != nil {
		t.Fatal(err)
	}
	got, err := GetSegQuality(d, 1, 2, "")
	if err != nil || got == nil || got.EwmaMs != 55 || got.Samples != 6 {
		t.Fatalf("seg quality = %+v, %v", got, err)
	}
	// Two merges into one bucket must weight by samples: (100*10 + 200*30)/40 = 175.
	if err := UpsertSegQualityHist(d, 1000, 1, 2, "", 100, 0, 10); err != nil {
		t.Fatal(err)
	}
	if err := UpsertSegQualityHist(d, 1000, 1, 2, "", 200, 50, 30); err != nil {
		t.Fatal(err)
	}
	var avg, fail float64
	var n int
	if err := d.QueryRow(`SELECT avg_ms, fail_pct, samples FROM seg_quality_hist WHERE bucket=1000 AND from_node_id=1 AND to_node_id=2`).Scan(&avg, &fail, &n); err != nil {
		t.Fatal(err)
	}
	if avg != 175 || n != 40 || fail != 37.5 {
		t.Fatalf("hist merge = avg %v fail %v n %d, want 175/37.5/40", avg, fail, n)
	}
}

func TestSwitchLogAndCounters(t *testing.T) {
	d := openTestDB(t)
	now := time.Now().Unix()
	from := int64(11)
	id, err := InsertSwitchLog(d, &SwitchLogEntry{GroupID: 5, RuleID: 9, FromChain: &from, ToChain: 12, Reason: "quality", Actor: "system", Result: "pending", At: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := UpdateSwitchLogResult(d, id, "applied", ""); err != nil {
		t.Fatal(err)
	}
	entries, err := ListSwitchLog(d, 5, 10)
	if err != nil || len(entries) != 1 || entries[0].Result != "applied" || entries[0].FromChain == nil || *entries[0].FromChain != 11 {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	if n, _ := CountSwitchesSince(d, now-10); n != 1 {
		t.Fatalf("CountSwitchesSince = %d, want 1", n)
	}
	if n, _ := CountGroupQualitySwitchesSince(d, 5, now-10); n != 1 {
		t.Fatalf("CountGroupQualitySwitchesSince = %d, want 1", n)
	}
	if n, _ := CountSwitchesSince(d, now+10); n != 0 {
		t.Fatalf("CountSwitchesSince future = %d, want 0", n)
	}
}

func TestRuleTrafficTodayAndRecent(t *testing.T) {
	d := openTestDB(t)
	now := time.Now()
	hour := hourKey(now)
	yesterdayHour := hourKey(now.Add(-26 * time.Hour))
	ins := func(h string, ruleID, up, down int64) {
		if _, err := d.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES (?, 1, ?, ?, ?, 0)`, h, ruleID, up, down); err != nil {
			t.Fatal(err)
		}
	}
	ins(hour, 42, 100, 50)
	ins(exitBytesSummaryHour, 42, 999999, 0) // summary row must be excluded
	ins(yesterdayHour, 42, 777, 0)
	today, err := RuleTrafficToday(d, now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if today[42] != 150 {
		t.Fatalf("today = %d, want 150", today[42])
	}
	recent, err := RuleTrafficRecent(d, now.Unix(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if recent[42] != 150 {
		t.Fatalf("recent(1h) = %d, want 150", recent[42])
	}
}

func TestSwitchExclusionReason(t *testing.T) {
	d := openTestDB(t)
	uid, err := CreateUser(d, "lg-excl", "x", "user")
	if err != nil {
		t.Fatal(err)
	}
	n1, _ := CreateNode(d, "n1", "https://p", "t1")
	n2, _ := CreateNode(d, "n2", "https://p", "t2")
	if err := GrantNode(d, uid, n1.ID, 5, 0); err != nil {
		t.Fatal(err)
	}
	r := &Rule{NodeID: 1, Proto: "tcp", ExitHost: "9.9.9.9", ExitPort: 8443}
	r.OwnerID.Valid = true
	r.OwnerID.Int64 = uid

	// Granted via passes.
	reason, err := SwitchExclusionReason(d, r, []int64{n1.ID})
	if err != nil || reason != "" {
		t.Fatalf("granted via: reason=%q err=%v", reason, err)
	}
	// Ungranted via does NOT exclude in the push set (the CTE joins
	// user_nodes; revocation deletes rules instead). Grant existence is
	// enforced separately by the executor's edit-path check.
	reason, err = SwitchExclusionReason(d, r, []int64{n2.ID})
	if err != nil || reason != "" {
		t.Fatalf("ungranted via: reason=%q err=%v, want empty (join semantics)", reason, err)
	}
	// Quota exhausted on the granted node also excludes.
	if err := GrantNode(d, uid, n2.ID, 5, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE user_nodes SET cycle_raw=100 WHERE user_id=? AND node_id=?`, uid, n2.ID); err != nil {
		t.Fatal(err)
	}
	reason, err = SwitchExclusionReason(d, r, []int64{n2.ID})
	if err != nil || reason == "" {
		t.Fatalf("quota-exhausted via: reason=%q err=%v, want non-empty", reason, err)
	}
	// Disabled rule excludes regardless.
	r.Disabled = true
	reason, _ = SwitchExclusionReason(d, r, []int64{n1.ID})
	if reason == "" {
		t.Fatalf("disabled rule: reason empty, want non-empty")
	}
}
