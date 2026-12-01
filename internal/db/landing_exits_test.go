package db

import (
	"database/sql"
	"testing"
)

func inputs(hosts ...string) []LandingExitInput {
	out := make([]LandingExitInput, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, LandingExitInput{Host: h, Port: 443, Name: "n-" + h, Protocol: "vless", URI: "vless://x@" + h + ":443"})
	}
	return out
}

func TestSyncUserLandingExitsLifecycle(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)

	// initial sync materializes present=1 rows
	_, synced, err := SyncUserLandingExits(d, uid, inputs("a.com", "b.com"), "", "")
	if err != nil || !synced {
		t.Fatalf("sync: synced=%v err=%v", synced, err)
	}
	exits, _ := ListUserLandingExits(d, uid)
	if len(exits) != 2 || !exits[0].Present {
		t.Fatalf("want 2 present rows, got %+v", exits)
	}

	// quota/used survive a re-sync and a disappearance
	if _, _, err := SetUserLandingExitQuota(d, uid, "a.com", 443, 1000); err != nil {
		t.Fatal(err)
	}
	d.Exec(`UPDATE user_landing_exits SET used_bytes=500 WHERE user_id=? AND host='a.com'`, uid)
	_, synced, _ = SyncUserLandingExits(d, uid, inputs("b.com"), "", "")
	if !synced {
		t.Fatal("second sync should apply")
	}
	rows, _ := ListUserLandingExits(d, uid)
	var a *LandingExit
	for _, e := range rows {
		if e.Host == "a.com" {
			a = e
		}
	}
	if a == nil || a.Present || a.QuotaBytes != 1000 || a.UsedBytes != 500 {
		t.Fatalf("a.com should be present=0 with ledger kept, got %+v", a)
	}

	// returning exit resumes the same ledger
	SyncUserLandingExits(d, uid, inputs("a.com", "b.com"), "", "")
	rows, _ = ListUserLandingExits(d, uid)
	for _, e := range rows {
		if e.Host == "a.com" && (!e.Present || e.UsedBytes != 500) {
			t.Fatalf("returning exit lost ledger: %+v", e)
		}
	}
}

func TestSyncSweepsEmptyLedgerResiduals(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)

	// Two exits materialize; neither carries a ledger.
	SyncUserLandingExits(d, uid, inputs("a.com", "b.com"), "", "")

	// b.com drops out of the source with an empty ledger — nothing to resume —
	// so it is deleted outright, not kept as a present=0 "not in source" row.
	if _, synced, err := SyncUserLandingExits(d, uid, inputs("a.com"), "", ""); err != nil || !synced {
		t.Fatalf("sync: synced=%v err=%v", synced, err)
	}
	if exits, _ := ListUserLandingExits(d, uid); len(exits) != 1 || exits[0].Host != "a.com" {
		t.Fatalf("empty-ledger residual should be deleted, got %+v", exits)
	}

	// a.com now carries usage; clearing the whole source keeps it as present=0
	// because its ledger still enforces and its usage must survive.
	d.Exec(`UPDATE user_landing_exits SET used_bytes=500 WHERE user_id=? AND host='a.com'`, uid)
	SyncUserLandingExits(d, uid, nil, "", "")
	exits, _ := ListUserLandingExits(d, uid)
	if len(exits) != 1 || exits[0].Present || exits[0].UsedBytes != 500 {
		t.Fatalf("ledger-bearing exit must be kept present=0, got %+v", exits)
	}

	// once its ledger is emptied, the next sync sweeps the stale residual even
	// though it was already at present=0.
	d.Exec(`UPDATE user_landing_exits SET used_bytes=0 WHERE user_id=?`, uid)
	SyncUserLandingExits(d, uid, nil, "", "")
	if exits, _ = ListUserLandingExits(d, uid); len(exits) != 0 {
		t.Fatalf("emptied residual should be swept, got %+v", exits)
	}
}

func TestSyncPreservesRepoSource(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	if _, _, err := SyncUserLandingExits(d, uid, inputs("repo.com"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE user_landing_exits SET source='repo', name='from-repo', uri='vless://repo@repo.com:443' WHERE user_id=? AND host='repo.com'`, uid); err != nil {
		t.Fatal(err)
	}
	if _, synced, err := SyncUserLandingExits(d, uid, []LandingExitInput{
		{Host: "repo.com", Port: 443, Name: "from-sub", Protocol: "ss", URI: "ss://sub@repo.com:443"},
		{Host: "auto.com", Port: 443, Name: "n-auto", Protocol: "vless", URI: "vless://x@auto.com:443"},
	}, "", ""); err != nil || !synced {
		t.Fatalf("sync: synced=%v err=%v", synced, err)
	}
	exits, _ := ListUserLandingExits(d, uid)
	var repo, auto *LandingExit
	for _, e := range exits {
		switch e.Host {
		case "repo.com":
			repo = e
		case "auto.com":
			auto = e
		}
	}
	if repo == nil || repo.Source != "repo" || repo.Name != "from-repo" || repo.URI != "vless://repo@repo.com:443" {
		t.Fatalf("repo row must be left alone, got %+v", repo)
	}
	if auto == nil || auto.Source != "auto" || !auto.Present {
		t.Fatalf("new auto row missing: %+v", auto)
	}
}

func TestSyncDiscardsStaleSource(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	d.Exec(`UPDATE users SET landing_sub_url='https://new.example/sub' WHERE id=?`, uid)
	_, synced, err := SyncUserLandingExits(d, uid, inputs("a.com"), "https://old.example/sub", "")
	if err != nil {
		t.Fatal(err)
	}
	if synced {
		t.Fatal("sync resolved from a stale source must be discarded")
	}
	if exits, _ := ListUserLandingExits(d, uid); len(exits) != 0 {
		t.Fatalf("no rows expected, got %d", len(exits))
	}
}

func TestSyncReturnsFlippedOverQuotaKeys(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	SyncUserLandingExits(d, uid, inputs("a.com"), "", "")
	SetUserLandingExitQuota(d, uid, "a.com", 443, 100)
	d.Exec(`UPDATE user_landing_exits SET cycle_raw=100 WHERE user_id=?`, uid)

	// present 1→0 on an exhausted exit lifts its push exclusion
	flipped, _, _ := SyncUserLandingExits(d, uid, nil, "", "")
	if len(flipped) != 1 || flipped[0].Host != "a.com" {
		t.Fatalf("want a.com flipped, got %+v", flipped)
	}
	// present 0→1 re-imposes it
	flipped, _, _ = SyncUserLandingExits(d, uid, inputs("a.com"), "", "")
	if len(flipped) != 1 {
		t.Fatalf("want flip back reported, got %+v", flipped)
	}
	// steady state reports nothing
	flipped, _, _ = SyncUserLandingExits(d, uid, inputs("a.com"), "", "")
	if len(flipped) != 0 {
		t.Fatalf("no flip expected, got %+v", flipped)
	}
}

func TestExitQuotaHelpers(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	SyncUserLandingExits(d, uid, inputs("a.com"), "", "")

	if updated, present, _ := SetUserLandingExitQuota(d, uid, "a.com", 443, 100); !updated || !present {
		t.Fatal("quota update on present row")
	}
	if updated, _, _ := SetUserLandingExitQuota(d, uid, "nope.com", 443, 100); updated {
		t.Fatal("missing row must report updated=false")
	}
	d.Exec(`UPDATE user_landing_exits SET cycle_raw=150 WHERE user_id=?`, uid)
	keys, _ := ExitsExceedingQuota(d, uid)
	if len(keys) != 1 || keys[0].Host != "a.com" {
		t.Fatalf("want a.com exceeding, got %+v", keys)
	}
	if _, _, err := ResetUserLandingExitTraffic(d, uid, "a.com", 443); err != nil {
		t.Fatal(err)
	}
	if keys, _ = ExitsExceedingQuota(d, uid); len(keys) != 0 {
		t.Fatal("reset should clear the overrun")
	}

	// delete is restricted to residual rows (force=false refuses present=1)
	if st, _, _ := DeleteUserLandingExit(d, uid, "a.com", 443, false); st != "present" {
		t.Fatalf("present row must refuse delete, got %q", st)
	}
	SyncUserLandingExits(d, uid, nil, "", "")
	if st, _, _ := DeleteUserLandingExit(d, uid, "a.com", 443, false); st != "deleted" {
		t.Fatalf("residual row should delete, got %q", st)
	}
	if st, _, _ := DeleteUserLandingExit(d, uid, "a.com", 443, false); st != "notfound" {
		t.Fatalf("gone row is notfound, got %q", st)
	}
}

func TestExitsExceedingQuotaUsesRawCounter(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	SyncUserLandingExits(d, uid, inputs("a.com"), "", "")
	SetUserLandingExitQuota(d, uid, "a.com", 443, 1000)
	d.Exec(`UPDATE users SET billing_rate=5, billing_rate_milli=5000 WHERE id=?`, uid)
	d.Exec(`UPDATE user_landing_exits SET cycle_raw=600 WHERE user_id=?`, uid)
	if keys, _ := ExitsExceedingQuota(d, uid); len(keys) != 0 {
		t.Fatalf("raw 600 of 1000 must not exceed even at rate 5, got %+v", keys)
	}
	d.Exec(`UPDATE user_landing_exits SET cycle_raw=1000 WHERE user_id=?`, uid)
	keys, err := ExitsExceedingQuota(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0].Host != "a.com" {
		t.Fatalf("raw 1000 of 1000 must exceed, got %+v", keys)
	}
}

func TestCycleResetClearsExitLedger(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	SyncUserLandingExits(d, uid, inputs("a.com"), "", "")
	d.Exec(`UPDATE user_landing_exits SET used_bytes=500 WHERE user_id=?`, uid)
	d.Exec(`UPDATE users SET traffic_reset_days=30, created_at=strftime('%s','now')-31*86400, last_traffic_reset_at=0 WHERE id=?`, uid)
	u, _ := GetUserByID(d, uid)
	if reset, err := CheckAndResetTrafficCycle(d, u); err != nil || !reset {
		t.Fatalf("reset=%v err=%v", reset, err)
	}
	exits, _ := ListUserLandingExits(d, uid)
	if exits[0].UsedBytes != 0 {
		t.Fatalf("cycle reset must clear the exit ledger, got %d", exits[0].UsedBytes)
	}

	SyncUserLandingExits(d, uid, inputs("a.com"), "", "")
	d.Exec(`UPDATE user_landing_exits SET used_bytes=500 WHERE user_id=?`, uid)
	if err := ResetAllUserTraffic(d, uid); err != nil {
		t.Fatal(err)
	}
	exits, _ = ListUserLandingExits(d, uid)
	if exits[0].UsedBytes != 0 {
		t.Fatal("manual full reset must clear the exit ledger too")
	}
}

func TestOpenStripsLegacyExitNameSuffixes(t *testing.T) {
	path := t.TempDir() + "/test.db"
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	uid := createTestUser(t, d)
	ins := []LandingExitInput{
		{Host: "a.com", Port: 443, Name: "boil-hkt ^~2~^", Protocol: "ss", URI: "ss://x@a.com:443"},
		{Host: "b.com", Port: 443, Name: "plain", Protocol: "vless", URI: "vless://x@b.com:443"},
	}
	if _, _, err := SyncUserLandingExits(d, uid, ins, "", ""); err != nil {
		t.Fatal(err)
	}
	// Simulate a DB written before parsing stripped the suffix.
	if _, err := d.Exec(`UPDATE user_landing_exits SET name='boil-hkt ^~2~^' WHERE host='a.com'`); err != nil {
		t.Fatal(err)
	}
	d.Close()

	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	exits, err := ListUserLandingExits(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	byHost := map[string]string{}
	for _, e := range exits {
		byHost[e.Host] = e.Name
	}
	if byHost["a.com"] != "boil-hkt" {
		t.Errorf("a.com name = %q, want %q", byHost["a.com"], "boil-hkt")
	}
	if byHost["b.com"] != "plain" {
		t.Errorf("b.com name = %q, want %q", byHost["b.com"], "plain")
	}
}

func TestLandingExitNameOverride(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	if _, _, err := SyncUserLandingExits(d, uid, inputs("a.com"), "", ""); err != nil {
		t.Fatal(err)
	}

	// unknown row: no update, no error
	updated, err := SetUserLandingExitName(d, uid, "nope.com", 443, "x")
	if err != nil || updated {
		t.Fatalf("unknown row: updated=%v err=%v", updated, err)
	}

	updated, err = SetUserLandingExitName(d, uid, "a.com", 443, "香港 01")
	if err != nil || !updated {
		t.Fatalf("set: updated=%v err=%v", updated, err)
	}

	// the override must survive a re-sync that overwrites the parsed name
	if _, _, err := SyncUserLandingExits(d, uid, inputs("a.com"), "", ""); err != nil {
		t.Fatal(err)
	}
	exits, _ := ListUserLandingExits(d, uid)
	if len(exits) != 1 || exits[0].NameOverride != "香港 01" || exits[0].Name != "n-a.com" {
		t.Fatalf("override lost or name corrupted: %+v", exits[0])
	}

	// empty name clears the override
	if _, err := SetUserLandingExitName(d, uid, "a.com", 443, ""); err != nil {
		t.Fatal(err)
	}
	exits, _ = ListUserLandingExits(d, uid)
	if exits[0].NameOverride != "" {
		t.Fatalf("override not cleared: %+v", exits[0])
	}
}

func TestPropagateRepoExitChangeEndpointAndMetadata(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	a, _ := CreateNode(d, "entry", "", "")
	b, _ := CreateNode(d, "mid", "", "")
	_ = UpdateNodeRelayHost(d, a.ID, "1.1.1.1")
	_ = UpdateNodeRelayHost(d, b.ID, "2.2.2.2")

	// Repo-imported landing exit (source=repo) at old endpoint.
	if _, err := AppendUserLandingExits(d, uid, []LandingExitInput{{
		Host: "old.exit", Port: 443, Name: "old-name", Protocol: "vless", URI: "vless://x@old.exit:443",
	}}); err != nil {
		t.Fatal(err)
	}
	// Admin display rename must survive cascade.
	if _, err := SetUserLandingExitName(d, uid, "old.exit", 443, "我的落地"); err != nil {
		t.Fatal(err)
	}
	d.Exec(`UPDATE user_landing_exits SET used_bytes=100, quota_bytes=1000, expires_at=1600000000 WHERE user_id=? AND host='old.exit'`, uid)

	// Auto-synced exit at same host:port must NOT be rewritten (source!=repo).
	if _, _, err := SyncUserLandingExits(d, uid, []LandingExitInput{{
		Host: "other.exit", Port: 443, Name: "sub", Protocol: "ss", URI: "ss://x@other.exit:443",
	}}, "", ""); err != nil {
		t.Fatal(err)
	}

	r := &Rule{NodeID: a.ID, OwnerID: sqlNull(uid), Name: "r1", Proto: "tcp", ExitHost: "old.exit", ExitPort: 443}
	tx, _ := d.Begin()
	id, err := CreateRule(tx, r)
	if err != nil {
		t.Fatal(err)
	}
	r.ID = id
	if _, _, _, err := RegenerateRule(tx, r, []HopInput{
		{NodeID: a.ID, Mode: "userspace", ViaNodeID: a.ID},
		{NodeID: b.ID, Mode: "kernel", ViaNodeID: b.ID},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	hops, _ := ListRuleHops(d, id)
	if len(hops) != 2 || hops[1].TargetHost != "old.exit" || hops[1].TargetPort != 443 {
		t.Fatalf("precondition last hop: %+v", hops)
	}
	// Intermediate hop targets mid relay, not the exit — must stay put.
	midHost, midPort := hops[0].TargetHost, hops[0].TargetPort

	prop, err := PropagateRepoExitChange(d, "old.exit", "new.exit", 443, 8443,
		"new-name", "ss", "ss://y@new.exit:8443", 1_700_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if !prop.EndpointChanged || prop.ExitsUpdated != 1 || prop.RulesUpdated != 1 {
		t.Fatalf("prop summary: %+v", prop)
	}
	if len(prop.NodeIDs) != 2 {
		t.Fatalf("want 2 nodes for redispatch, got %v", prop.NodeIDs)
	}

	exits, _ := ListUserLandingExits(d, uid)
	var moved, other *LandingExit
	for _, e := range exits {
		switch e.Host {
		case "new.exit":
			moved = e
		case "other.exit":
			other = e
		case "old.exit":
			t.Fatalf("old repo exit should be gone: %+v", e)
		}
	}
	if moved == nil || moved.Port != 8443 || moved.Name != "new-name" || moved.Protocol != "ss" ||
		moved.URI != "ss://y@new.exit:8443" || moved.ExpiresAt != 1_600_000_000 ||
		moved.NameOverride != "我的落地" || moved.UsedBytes != 100 || moved.QuotaBytes != 1000 ||
		moved.Source != "repo" {
		t.Fatalf("moved exit wrong: %+v", moved)
	}
	if other == nil || other.Port != 443 {
		t.Fatalf("non-repo exit must remain: %+v", other)
	}
	if other.Source != "auto" {
		t.Fatalf("non-repo exit source want auto, got %q", other.Source)
	}

	got, _ := GetRule(d, id)
	if got.ExitHost != "new.exit" || got.ExitPort != 8443 {
		t.Fatalf("rule exit not updated: %+v", got)
	}
	hops, _ = ListRuleHops(d, id)
	if hops[0].TargetHost != midHost || hops[0].TargetPort != midPort {
		t.Fatalf("intermediate hop rewritten: %+v", hops[0])
	}
	if hops[1].TargetHost != "new.exit" || hops[1].TargetPort != 8443 {
		t.Fatalf("last hop not updated: %+v", hops[1])
	}

	// Metadata-only: same host:port refreshes name/uri, leaves the user expiry, no redispatch.
	prop2, err := PropagateRepoExitChange(d, "new.exit", "new.exit", 8443, 8443,
		"meta-name", "ss", "ss://z@new.exit:8443", 1_800_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if prop2.EndpointChanged || prop2.ExitsUpdated != 1 || len(prop2.NodeIDs) != 0 {
		t.Fatalf("metadata prop: %+v", prop2)
	}
	exits, _ = ListUserLandingExits(d, uid)
	for _, e := range exits {
		if e.Host == "new.exit" {
			if e.Name != "meta-name" || e.URI != "ss://z@new.exit:8443" || e.ExpiresAt != 1_600_000_000 || e.NameOverride != "我的落地" {
				t.Fatalf("metadata refresh failed: %+v", e)
			}
		}
	}
}

func TestPropagateRepoExitChangeMergeConflict(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)

	if _, err := AppendUserLandingExits(d, uid, []LandingExitInput{
		{Host: "old.exit", Port: 443, Name: "from-repo", Protocol: "vless", URI: "vless://a@old.exit:443"},
		{Host: "new.exit", Port: 443, Name: "already", Protocol: "ss", URI: "ss://b@new.exit:443"},
	}); err != nil {
		t.Fatal(err)
	}
	d.Exec(`UPDATE user_landing_exits SET used_bytes=10, quota_bytes=100 WHERE user_id=? AND host='old.exit'`, uid)
	d.Exec(`UPDATE user_landing_exits SET used_bytes=20, quota_bytes=50 WHERE user_id=? AND host='new.exit'`, uid)

	// Manual rule pointing at old endpoint (not tied to landing source).
	a, _ := CreateNode(d, "entry", "", "")
	_ = UpdateNodeRelayHost(d, a.ID, "1.1.1.1")
	r := &Rule{NodeID: a.ID, OwnerID: sqlNull(uid), Name: "r", Proto: "tcp", ExitHost: "old.exit", ExitPort: 443}
	tx, _ := d.Begin()
	id, err := CreateRule(tx, r)
	if err != nil {
		t.Fatal(err)
	}
	r.ID = id
	if _, _, _, err := RegenerateRule(tx, r, []HopInput{{NodeID: a.ID, Mode: "userspace", ViaNodeID: a.ID}}, nil); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()

	prop, err := PropagateRepoExitChange(d, "old.exit", "new.exit", 443, 443,
		"merged-name", "vless", "vless://c@new.exit:443", 0)
	if err != nil {
		t.Fatal(err)
	}
	if prop.ExitsUpdated != 1 || prop.RulesUpdated != 1 {
		t.Fatalf("prop: %+v", prop)
	}

	exits, _ := ListUserLandingExits(d, uid)
	if len(exits) != 1 {
		t.Fatalf("want 1 exit after merge, got %+v", exits)
	}
	e := exits[0]
	if e.Host != "new.exit" || e.UsedBytes != 30 || e.QuotaBytes != 100 || e.Name != "merged-name" || e.Source != "repo" {
		t.Fatalf("merge wrong: %+v", e)
	}
	got, _ := GetRule(d, id)
	if got.ExitHost != "new.exit" || got.ExitPort != 443 {
		t.Fatalf("rule: %+v", got)
	}
}

func TestStopRepoExitUseDisablesOnlyRepoRules(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	other := createTestUser(t, d)
	a, _ := CreateNode(d, "entry", "", "")
	_ = UpdateNodeRelayHost(d, a.ID, "1.1.1.1")
	if _, err := AppendUserLandingExits(d, uid, []LandingExitInput{{
		Host: "exit.example", Port: 443, Name: "repo", Protocol: "ss", URI: "ss://x@exit.example:443",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SyncUserLandingExits(d, other, []LandingExitInput{{
		Host: "exit.example", Port: 443, Name: "sub", Protocol: "ss", URI: "ss://y@exit.example:443",
	}}, "", ""); err != nil {
		t.Fatal(err)
	}
	makeRule := func(owner int64, name string) int64 {
		t.Helper()
		r := &Rule{NodeID: a.ID, OwnerID: sqlNull(owner), Name: name, Proto: "tcp", ExitHost: "exit.example", ExitPort: 443}
		tx, _ := d.Begin()
		id, err := CreateRule(tx, r)
		if err != nil {
			t.Fatal(err)
		}
		r.ID = id
		if _, _, _, err := RegenerateRule(tx, r, []HopInput{{NodeID: a.ID, Mode: "userspace", ViaNodeID: a.ID}}, nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	repoRule := makeRule(uid, "repo-rule")
	subRule := makeRule(other, "sub-rule")

	n, nodes, err := StopRepoExitUse(d, "exit.example", 443)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || len(nodes) != 1 || nodes[0] != a.ID {
		t.Fatalf("stop result rules=%d nodes=%v", n, nodes)
	}
	got, _ := GetRule(d, repoRule)
	if !got.Disabled {
		t.Fatal("repo user's rule should be disabled")
	}
	otherRule, _ := GetRule(d, subRule)
	if otherRule.Disabled {
		t.Fatal("subscription rule at the same address must stay enabled")
	}
	exits, _ := ListUserLandingExits(d, uid)
	if len(exits) != 1 || exits[0].Present {
		t.Fatalf("repo exit should stay in the ledger and be absent: %+v", exits)
	}
	subExits, _ := ListUserLandingExits(d, other)
	if len(subExits) != 1 || !subExits[0].Present || subExits[0].Source == "repo" {
		t.Fatalf("non-repo exit changed: %+v", subExits)
	}
}

// sqlNull wraps an int64 for Rule.OwnerID in tests.
func sqlNull(v int64) sql.NullInt64 {
	return sql.NullInt64{Int64: v, Valid: true}
}

func TestCountAndListRepoExitUsers(t *testing.T) {
	d := openTestDB(t)
	u1 := createTestUser(t, d)
	u2 := createTestUser(t, d)
	u3 := createTestUser(t, d)

	// u1,u2 hold host a:443 from repo; u3 holds different endpoint.
	if _, err := AppendUserLandingExits(d, u1, []LandingExitInput{
		{Host: "a.exit", Port: 443, Name: "A", Protocol: "ss", URI: "ss://x@a.exit:443"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := AppendUserLandingExits(d, u2, []LandingExitInput{
		{Host: "a.exit", Port: 443, Name: "A2", Protocol: "ss", URI: "ss://x@a.exit:443"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := AppendUserLandingExits(d, u3, []LandingExitInput{
		{Host: "b.exit", Port: 443, Name: "B", Protocol: "ss", URI: "ss://x@b.exit:443"},
	}); err != nil {
		t.Fatal(err)
	}
	// present=0 should not count
	d.Exec(`UPDATE user_landing_exits SET present=0 WHERE user_id=? AND host='a.exit'`, u2)
	// auto source should not count
	if _, _, err := SyncUserLandingExits(d, u3, []LandingExitInput{
		{Host: "a.exit", Port: 443, Name: "auto-a", Protocol: "vless", URI: "vless://x@a.exit:443"},
	}, "", ""); err != nil {
		t.Fatal(err)
	}

	counts, err := CountRepoExitUsers(d)
	if err != nil {
		t.Fatal(err)
	}
	if counts["a.exit:443"] != 1 {
		t.Fatalf("a.exit count want 1 (only u1 present+repo), got %v", counts)
	}
	if counts["b.exit:443"] != 1 {
		t.Fatalf("b.exit count want 1, got %v", counts)
	}

	// Restore u2 present and set name override; attach a rule for u1.
	d.Exec(`UPDATE user_landing_exits SET present=1 WHERE user_id=? AND host='a.exit'`, u2)
	SetUserLandingExitName(d, u2, "a.exit", 443, "改名落地")

	n, _ := CreateNode(d, "entry", "", "")
	_ = UpdateNodeRelayHost(d, n.ID, "1.1.1.1")
	r := &Rule{NodeID: n.ID, OwnerID: sqlNull(u1), Name: "r1", Proto: "tcp", ExitHost: "a.exit", ExitPort: 443}
	tx, _ := d.Begin()
	id, err := CreateRule(tx, r)
	if err != nil {
		t.Fatal(err)
	}
	r.ID = id
	if _, _, _, err := RegenerateRule(tx, r, []HopInput{{NodeID: n.ID, Mode: "userspace", ViaNodeID: n.ID}}, nil); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()

	users, err := ListRepoExitUsers(d, "a.exit", 443)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 2 {
		t.Fatalf("want 2 users, got %+v", users)
	}
	// ordered by username
	byID := map[int64]RepoExitUser{}
	for _, u := range users {
		byID[u.UserID] = u
	}
	if byID[u1].RuleCount != 1 {
		t.Fatalf("u1 rule_count want 1, got %+v", byID[u1])
	}
	if byID[u2].NameOverride != "改名落地" || byID[u2].RuleCount != 0 {
		t.Fatalf("u2 wrong: %+v", byID[u2])
	}

	counts, _ = CountRepoExitUsers(d)
	if counts["a.exit:443"] != 2 {
		t.Fatalf("after restore want 2, got %v", counts)
	}
}
