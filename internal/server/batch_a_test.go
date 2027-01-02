package server

// Batch A (v0.26.8) acceptance tests:
//  1. reconciliation: the three ledgers line up per node (physical /
//     billed-as-last-hop / unattributed by reason) and the hop structure
//     explains the difference;
//  2. unattributed spike alert fires once, cools down, and recovers;
//  3. traffic-pack alerts fire at 80% and 100% once per cycle and reset
//     on a new cycle;
//  4. the daily report hits all four sections, is stored with sent=false
//     when no channel exists (never faked), and sends exactly one
//     message when a channel is configured;
//  5. segment alert state persists: trigger -> panel restart -> no
//     second trigger for the same ongoing incident, recovery still sent.

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nft/internal/db"
)

func swapAlertHTTP(t *testing.T) *alertCapture {
	t.Helper()
	oldClient := alertHTTP
	alertHTTP = &http.Client{Timeout: nodeAlertHTTPTimeout}
	t.Cleanup(func() { alertHTTP = oldClient })
	cap := &alertCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	t.Cleanup(srv.Close)
	return cap
}

func TestReconcileThreeLedgers(t *testing.T) {
	d := openDB(t)
	n1, err := db.CreateNode(d, "recon-1", "https://p", "tok1")
	if err != nil {
		t.Fatal(err)
	}
	n2, err := db.CreateNode(d, "recon-2", "https://p", "tok2")
	if err != nil {
		t.Fatal(err)
	}
	n3, err := db.CreateNode(d, "recon-3", "https://p", "tok3")
	if err != nil {
		t.Fatal(err)
	}
	hour := db.HourKeyOf(time.Now())
	// Physical: n1 1000 (up 600 + down 400), n2 500.
	if _, err := d.Exec(`INSERT INTO traffic_node(hour,node_id,up,down) VALUES(?,?,600,400),(?,?,300,200)`, hour, n1.ID, hour, n2.ID); err != nil {
		t.Fatal(err)
	}
	// Rule 42's last hop is n2; rule 43's last hop is n1 (via entry on n1).
	// Rule 44: n1 entry -> n2 relay -> n3 last (exercises the relay count).
	if _, err := d.Exec(`INSERT INTO hop_map(node_id,hop_key,proto,port,hop_id,rule_id,user_id,via_node_id,exit_host,exit_port,is_last,position,one_way,seg_first) VALUES
		(?, 'k1','tcp',20001,1,42,7,0,'',0,0,0,0,1),
		(?, 'k2','tcp',20002,2,42,7,0,'x',443,1,1,0,0),
		(?, 'k3','tcp',20003,3,43,7,0,'y',443,1,0,0,0),
		(?, 'k4','tcp',20004,4,44,7,0,'',0,0,0,0,0),
		(?, 'k5','tcp',20005,5,44,7,0,'',0,0,1,0,0),
		(?, 'k6','tcp',20006,6,44,7,0,'z',443,1,2,0,0)`, n1.ID, n2.ID, n1.ID, n1.ID, n2.ID, n3.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic(hour,user_id,rule_id,up,down,billed) VALUES(?,7,42,100,200,330),(?,7,43,50,50,110)`, hour, hour); err != nil {
		t.Fatal(err)
	}
	// Unattributed on n1: two reasons.
	if _, err := d.Exec(`INSERT INTO traffic_unattributed(hour,node_id,reason,up,down) VALUES(?,?,?,10,5),(?,?,?,3,2)`, hour, n1.ID, "no_hop_identity", hour, n1.ID, "legacy_frame"); err != nil {
		t.Fatal(err)
	}
	from := db.HourKeyOf(time.Now().Add(-time.Hour))
	to := db.HourKeyOf(time.Now().Add(time.Hour))
	rows, err := db.ReconcileNodes(d, from, to, from, to)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]db.ReconNodeRow{}
	for _, r := range rows {
		byID[r.NodeID] = r
	}
	r1 := byID[n1.ID]
	if r1.Physical != 1000 || r1.Billed != 110 || r1.Diff != 890 {
		t.Fatalf("n1 physical/billed/diff = %d/%d/%d, want 1000/110/890", r1.Physical, r1.Billed, r1.Diff)
	}
	if r1.Unattr != 20 || len(r1.Reasons) != 2 {
		t.Fatalf("n1 unattr = %d reasons %v, want 20 with 2 reasons", r1.Unattr, r1.Reasons)
	}
	if r1.FirstUnattrHour != hour {
		t.Fatalf("n1 first unattr hour = %q, want %q", r1.FirstUnattrHour, hour)
	}
	// Entry counts every rule whose chain starts on the node (a direct
	// rule's only hop is both its entry and its last hop).
	if r1.EntryHops != 3 || r1.LastHops != 1 || r1.RelayHops != 0 {
		t.Fatalf("n1 hops entry/relay/last = %d/%d/%d, want 3/0/1", r1.EntryHops, r1.RelayHops, r1.LastHops)
	}
	r2 := byID[n2.ID]
	if r2.Physical != 500 || r2.Billed != 330 || r2.LastHops != 1 || r2.RelayHops != 1 {
		t.Fatalf("n2 physical/billed/last/relay = %d/%d/%d/%d, want 500/330/1/1", r2.Physical, r2.Billed, r2.LastHops, r2.RelayHops)
	}
	r3 := byID[n3.ID]
	if r3.LastHops != 1 || r3.EntryHops != 0 {
		t.Fatalf("n3 hops entry/last = %d/%d, want 0/1", r3.EntryHops, r3.LastHops)
	}
}

func TestUnattrAlertFireCooldownRecover(t *testing.T) {
	swapAlertHTTP(t) // transport swap only; capture server below
	d := openDB(t)
	s := newServer(t, d)
	cap2 := &alertCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap2.handler))
	defer srv.Close()
	if err := db.SetSetting(d, "alert_webhook_url", srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(d, "unattr_alert_threshold_mb", "1"); err != nil {
		t.Fatal(err)
	}
	n, err := db.CreateNode(d, "unattr-node", "https://p", "tokU")
	if err != nil {
		t.Fatal(err)
	}
	hour := db.HourKeyOf(time.Now())
	if _, err := d.Exec(`INSERT INTO traffic_unattributed(hour,node_id,reason,up,down) VALUES(?,?,?,2097152,0)`, hour, n.ID, "no_hop_identity"); err != nil {
		t.Fatal(err)
	}
	s.scanUnattrAlerts(time.Now())
	if c := cap2.count("unattr_spike"); c != 1 {
		t.Fatalf("spike alerts = %d, want 1", c)
	}
	if txt := cap2.texts("unattr_spike"); len(txt) == 1 && !strings.Contains(txt[0], "no_hop_identity") {
		t.Fatalf("spike text should name the reason: %q", txt)
	}
	// Cooldown: immediate rescan must not re-fire.
	s.scanUnattrAlerts(time.Now())
	if c := cap2.count("unattr_spike"); c != 1 {
		t.Fatalf("spike alerts after rescan = %d, want 1 (cooldown)", c)
	}
	// Recovery: a different node whose state says alerted + zero for >1h
	// and no unattributed rows at all.
	n2, err := db.CreateNode(d, "unattr-node-2", "https://p", "tokU2")
	if err != nil {
		t.Fatal(err)
	}
	st := unattrAlertState{Alerted: true, AlertedAt: time.Now().Unix() - 7200, ZeroSince: time.Now().Unix() - 3700}
	b, _ := json.Marshal(st)
	if err := db.SetAlertState(d, "unattr|"+batchAItoa(n2.ID), string(b)); err != nil {
		t.Fatal(err)
	}
	s.scanUnattrAlerts(time.Now())
	if c := cap2.count("unattr_recovered"); c != 1 {
		t.Fatalf("recovery alerts = %d, want 1", c)
	}
}

func batchAItoa(v int64) string { return strconv.FormatInt(v, 10) }

func TestPackAlertsLevelsAndCycleReset(t *testing.T) {
	swapAlertHTTP(t)
	d := openDB(t)
	s := newServer(t, d)
	cap := &alertCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()
	if err := db.SetSetting(d, "alert_webhook_url", srv.URL); err != nil {
		t.Fatal(err)
	}
	n, err := db.CreateNode(d, "pack-node", "https://p", "tokP")
	if err != nil {
		t.Fatal(err)
	}
	const mb = 1024 * 1024
	if err := db.UpdateNodeTrafficPack(d, n.ID, 100*mb, 0); err != nil {
		t.Fatal(err)
	}
	hour := db.HourKeyOf(time.Now())
	add := func(bytes int64) {
		if _, err := d.Exec(`INSERT INTO traffic_node(hour,node_id,up,down) VALUES(?,?,?,0)
			ON CONFLICT(hour,node_id) DO UPDATE SET up=up+excluded.up`, hour, n.ID, bytes); err != nil {
			t.Fatal(err)
		}
	}
	add(85 * mb)
	s.scanPackAlerts(time.Now())
	if c := cap.count("node_pack_80"); c != 1 {
		t.Fatalf("80%% alerts = %d, want 1", c)
	}
	s.scanPackAlerts(time.Now())
	if c := cap.count("node_pack_80"); c != 1 {
		t.Fatalf("80%% alerts after rescan = %d, want 1 (no repeat in cycle)", c)
	}
	add(20 * mb) // 105MB total >= 100%
	s.scanPackAlerts(time.Now())
	if c := cap.count("node_pack_full"); c != 1 {
		t.Fatalf("100%% alerts = %d, want 1", c)
	}
	s.scanPackAlerts(time.Now())
	if c := cap.count("node_pack_full"); c != 1 {
		t.Fatalf("100%% alerts after rescan = %d, want 1", c)
	}
	// New cycle: a stale cycle key must reset the level — with usage
	// still at 105% the scan speaks again (at the 100% level; without
	// the reset it would stay silent forever).
	if err := db.SetAlertState(d, "pack|"+batchAItoa(n.ID), `{"cycle":"2000-01-01","level":100}`); err != nil {
		t.Fatal(err)
	}
	s.scanPackAlerts(time.Now())
	if c := cap.count("node_pack_full"); c != 2 {
		t.Fatalf("100%% alerts after cycle reset = %d, want 2 (level was reset)", c)
	}
	// Node without a pack never alerts.
	n2, err := db.CreateNode(d, "nopack-node", "https://p", "tokNP")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO traffic_node(hour,node_id,up,down) VALUES(?,?,?,0)`, hour, n2.ID, 999*mb); err != nil {
		t.Fatal(err)
	}
	s.scanPackAlerts(time.Now())
	if c := cap.count("node_pack_80") + cap.count("node_pack_full"); c != 3 {
		t.Fatalf("alerts after no-pack node = %d, want 3 (unchanged: 1x80 + 2x100)", c)
	}
}

func TestDailyReportFourSections(t *testing.T) {
	swapAlertHTTP(t)
	d := openDB(t)
	s := newServer(t, d)
	now := time.Now()
	mk := func(name string) int64 {
		id, err := db.CreateUser(d, name, "x", "user")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const gb = 1024 * 1024 * 1024
	expID := mk("exp-soon")
	if _, err := d.Exec(`UPDATE users SET expires_at=? WHERE id=?`, now.Unix()+3*86400, expID); err != nil {
		t.Fatal(err)
	}
	quotaID := mk("quota-high")
	if _, err := d.Exec(`UPDATE users SET traffic_quota_bytes=?, cycle_billed=? WHERE id=?`, gb, gb*9/10, quotaID); err != nil {
		t.Fatal(err)
	}
	anomID := mk("anom-user")
	if _, err := d.Exec(`UPDATE users SET traffic_quota_bytes=? WHERE id=?`, gb, anomID); err != nil {
		t.Fatal(err)
	}
	// Yesterday: anom-user billed 25% of quota (>= 20% threshold).
	loc := db.BusinessLocation()
	dayStart := time.Date(now.In(loc).Year(), now.In(loc).Month(), now.In(loc).Day(), 0, 0, 0, 0, loc)
	yHour := db.HourKeyOf(dayStart.AddDate(0, 0, -1).Add(12 * time.Hour))
	if _, err := d.Exec(`INSERT INTO traffic(hour,user_id,rule_id,up,down,billed) VALUES(?,?,1,0,0,?)`, yHour, anomID, gb/4); err != nil {
		t.Fatal(err)
	}
	// First run: no channel configured -> stored, sent=false, section (c)
	// is baseline-empty.
	rep, err := s.runDailyReport(now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sent {
		t.Fatal("report with no channel configured must be stored as sent=false")
	}
	for _, want := range []string{"exp-soon", "quota-high", "anom-user", "7 天内到期未续", "今日新增已停客户"} {
		if !strings.Contains(rep.Body, want) {
			t.Fatalf("report body missing %q:\n%s", want, rep.Body)
		}
	}
	// A user becomes stopped (disabled + expired) after the baseline.
	stopID := mk("stopped-new")
	if _, err := d.Exec(`UPDATE users SET disabled=1, expires_at=? WHERE id=?`, now.Unix()-3600, stopID); err != nil {
		t.Fatal(err)
	}
	rep2, err := s.runDailyReport(now)
	if err != nil {
		t.Fatal(err)
	}
	cIdx := strings.Index(rep2.Body, "今日新增已停客户")
	if cIdx < 0 || !strings.Contains(rep2.Body[cIdx:], "stopped-new") {
		t.Fatalf("section (c) should list stopped-new:\n%s", rep2.Body)
	}
	// Third run: same stopped user must NOT repeat.
	rep3, err := s.runDailyReport(now)
	if err != nil {
		t.Fatal(err)
	}
	cIdx = strings.Index(rep3.Body, "今日新增已停客户")
	dIdx := strings.Index(rep3.Body, "昨日跑量异常")
	if strings.Contains(rep3.Body[cIdx:dIdx], "stopped-new") {
		t.Fatalf("section (c) repeated a known stopped user:\n%s", rep3.Body)
	}
	// With a channel: exactly one daily_report message, sent=true.
	cap := &alertCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()
	if err := db.SetSetting(d, "alert_webhook_url", srv.URL); err != nil {
		t.Fatal(err)
	}
	rep4, err := s.runDailyReport(now)
	if err != nil {
		t.Fatal(err)
	}
	if !rep4.Sent {
		t.Fatal("report with channel configured should be sent=true")
	}
	if c := cap.count("daily_report"); c != 1 {
		t.Fatalf("daily_report messages = %d, want exactly 1", c)
	}
	reports, err := db.ListDailyReports(d, 10)
	if err != nil || len(reports) != 4 {
		t.Fatalf("stored reports = %d err=%v, want 4", len(reports), err)
	}
}

func TestSegAlertStateSurvivesRestart(t *testing.T) {
	swapAlertHTTP(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "panel.db")
	cap := &alertCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	defer srv.Close()

	open := func() (*Server, *sql.DB) {
		d, err := db.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := New(d)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetSetting(d, "alert_webhook_url", srv.URL); err != nil {
			t.Fatal(err)
		}
		if err := db.SetSetting(d, "seg_alert_cycles", "1"); err != nil {
			t.Fatal(err)
		}
		return s, d
	}

	s1, db1 := open()
	n1, err := db.CreateNode(db1, "seg-a", "https://p", "tokSA")
	if err != nil {
		t.Fatal(err)
	}
	n2, err := db.CreateNode(db1, "seg-b", "https://p", "tokSB")
	if err != nil {
		t.Fatal(err)
	}
	key := segRef{From: n1.ID, To: n2.ID}
	now := time.Now().Unix()
	old := now - 3600
	downNodes := map[int64]*db.Node{
		n1.ID: {ID: n1.ID, Name: "seg-a", LastSeen: &old},
		n2.ID: {ID: n2.ID, Name: "seg-b", LastSeen: &old},
	}
	cfg := s1.autoswitchCfg()
	s1.segAlertScan(cfg, now, downNodes, map[segRef]bool{key: true}, nil)
	if c := cap.count("seg_degraded"); c != 1 {
		t.Fatalf("first panel: degraded alerts = %d, want 1", c)
	}
	// Restart: stop the server, close and reopen the same database file.
	s1.Stop()
	db1.Close()

	s2, db2 := open()
	defer s2.Stop()
	defer db2.Close()
	cfg2 := s2.autoswitchCfg()
	now2 := time.Now().Unix()
	// Same ongoing incident after restart: NO second trigger.
	s2.segAlertScan(cfg2, now2, downNodes, map[segRef]bool{key: true}, nil)
	if c := cap.count("seg_degraded"); c != 1 {
		t.Fatalf("after restart: degraded alerts = %d, want still 1 (no re-fire)", c)
	}
	// Recovery after restart: nodes back + good samples -> one recovery.
	fresh := now2
	upNodes := map[int64]*db.Node{
		n1.ID: {ID: n1.ID, Name: "seg-a", Online: 1, LastSeen: &fresh},
		n2.ID: {ID: n2.ID, Name: "seg-b", Online: 1, LastSeen: &fresh},
	}
	if err := db.UpsertSegQuality(db2, &db.SegQuality{FromNodeID: n1.ID, ToNodeID: n2.ID, Target: "", EwmaMs: 20, BaselineMs: 20, Samples: 5, LastOKAt: now2, LastProbeAt: now2}); err != nil {
		t.Fatal(err)
	}
	s2.segAlertScan(cfg2, now2, upNodes, map[segRef]bool{key: true}, nil)
	if c := cap.count("seg_recovered"); c != 1 {
		t.Fatalf("after restart recovery: recovered alerts = %d, want 1", c)
	}
}
