package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"nft/internal/db"
)

// Batch A (v0.26.8): node reconciliation view + unattributed-traffic
// alerts, the admin daily customer report, and node traffic-pack alerts.
// Everything here is presentation/alerting over the existing ledgers —
// no counting, billing or forwarding logic changes.

// ---------- shared alert plumbing ----------

// alertChannels reads the configured push channels exactly like the node
// alert loop does.
func (s *Server) alertChannels() (webhook, token, chat string) {
	webhook, _ = db.GetSetting(s.DB, "alert_webhook_url")
	token, _ = db.GetSettingSecret(s.DB, "alert_telegram_bot_token")
	chat, _ = db.GetSetting(s.DB, "alert_telegram_chat_id")
	return strings.TrimSpace(webhook), strings.TrimSpace(token), strings.TrimSpace(chat)
}

func alertChannelName(webhook, token, chat string) string {
	switch {
	case webhook != "" && token != "" && chat != "":
		return "webhook+telegram"
	case webhook != "":
		return "webhook"
	case token != "" && chat != "":
		return "telegram"
	}
	return ""
}

// sendBatchAlert posts one event through the configured channels. It
// returns false when no channel is configured (caller must not pretend
// the message went out) or when posting failed.
func (s *Server) sendBatchAlert(event string, nodeID int64, name, detail string) bool {
	webhook, token, chat := s.alertChannels()
	if alertChannelName(webhook, token, chat) == "" {
		return false
	}
	ev := nodeAlert{Event: event, NodeID: nodeID, Name: name, Detail: detail, At: time.Now().Unix()}
	ev.Text = ev.text()
	ctx, cancel := context.WithTimeout(context.Background(), nodeAlertHTTPTimeout*2)
	defer cancel()
	if err := postNodeAlerts(ctx, webhook, token, chat, []nodeAlert{ev}); err != nil {
		log.Printf("batch-a: alert %s: %v", event, err)
		return false
	}
	return true
}

func fmtBytesShort(b int64) string {
	const gb = 1024 * 1024 * 1024
	const mb = 1024 * 1024
	switch {
	case b >= gb:
		return fmt.Sprintf("%.2f GB", float64(b)/gb)
	case b >= mb:
		return fmt.Sprintf("%.1f MB", float64(b)/mb)
	case b >= 1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	}
	return fmt.Sprintf("%d B", b)
}

// ---------- 1. node reconciliation view ----------

// apiReconcile serves the admin three-ledger comparison. Query params:
// period=today|month|custom (default today), from/to as YYYY-MM-DD
// (business time) for custom. Ranges are capped at 92 days so the hourly
// aggregation can never drag the panel.
func (s *Server) apiReconcile(w http.ResponseWriter, r *http.Request) {
	loc := db.BusinessLocation()
	now := time.Now().In(loc)
	q := r.URL.Query()
	period := q.Get("period")
	var from, to time.Time
	switch period {
	case "month":
		from = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
		to = now.Add(time.Hour)
	case "custom":
		f, err1 := time.ParseInLocation("2006-01-02", q.Get("from"), loc)
		t, err2 := time.ParseInLocation("2006-01-02", q.Get("to"), loc)
		if err1 != nil || err2 != nil {
			jsonErr(w, http.StatusBadRequest, "from/to 需为 YYYY-MM-DD")
			return
		}
		from = f
		to = t.AddDate(0, 0, 1) // inclusive end day
	default:
		period = "today"
		from = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
		to = now.Add(time.Hour)
	}
	if !to.After(from) || to.Sub(from) > 92*24*time.Hour {
		jsonErr(w, http.StatusBadRequest, "时段无效或超过 92 天上限")
		return
	}
	lastFrom := now.Add(-time.Hour)
	rows, err := db.ReconcileNodes(s.DB, db.HourKeyOf(from), db.HourKeyOf(to), db.HourKeyOf(lastFrom), db.HourKeyOf(now.Add(time.Hour)))
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	thresh := s.unattrThresholdBytes()
	for i := range rows {
		if rows[i].Reasons == nil {
			rows[i].Reasons = []db.ReconReason{}
		}
		_ = thresh
	}
	jsonOK(w, map[string]any{
		"period": period,
		"from":   from.Format("2006-01-02"),
		"to":     to.AddDate(0, 0, -1).Format("2006-01-02"),
		"rows":   rows,
		"note":   "物理量=traffic_node 每跳都记；计费量=traffic 账本中以该节点为末跳的 billed（按 hop_map 最新末跳身份归属）；两者本就不相等，差额由跳数分布解释。未归属量永不补计给用户。",
	})
}

func (s *Server) unattrThresholdBytes() int64 {
	v, _ := db.GetSetting(s.DB, "unattr_alert_threshold_mb")
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n <= 0 {
		n = 100
	}
	if n > 1024*1024 {
		n = 1024 * 1024
	}
	return n * 1024 * 1024
}

// ---------- unattributed-traffic spike alerts ----------

type unattrAlertState struct {
	Alerted   bool  `json:"alerted"`
	AlertedAt int64 `json:"alerted_at"`
	ZeroSince int64 `json:"zero_since"`
}

// scanUnattrAlerts compares each node's unattributed bytes over the last
// hour against the configured threshold. One alert per incident (with the
// seg-alert cooldown as the anti-spam rule); when the hourly growth has
// been zero for a full hour, one recovery alert follows. State persists
// in alert_state (batch A item 3 mechanism).
func (s *Server) scanUnattrAlerts(now time.Time) {
	loc := db.BusinessLocation()
	n := now.In(loc)
	from := db.HourKeyOf(n.Add(-time.Hour))
	to := db.HourKeyOf(n.Add(time.Hour))
	threshold := s.unattrThresholdBytes()
	cooldown := int64(s.autoswitchCfg().SegAlertCooldownS)
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		log.Printf("batch-a: unattr scan list nodes: %v", err)
		return
	}
	for _, node := range nodes {
		if node == nil || node.NodeType == "self" {
			continue
		}
		reasons, err := db.UnattrReasonsBetween(s.DB, node.ID, from, to)
		if err != nil {
			log.Printf("batch-a: unattr scan node %d: %v", node.ID, err)
			continue
		}
		var delta int64
		for _, rr := range reasons {
			delta += rr.Bytes
		}
		key := fmt.Sprintf("unattr|%d", node.ID)
		raw, _ := db.GetAlertState(s.DB, key)
		var st unattrAlertState
		if raw != "" {
			_ = json.Unmarshal([]byte(raw), &st)
		}
		before := st
		nowUnix := n.Unix()
		if delta > threshold {
			st.ZeroSince = 0
			if !st.Alerted || nowUnix-st.AlertedAt >= cooldown {
				parts := make([]string, 0, len(reasons))
				for _, rr := range reasons {
					parts = append(parts, fmt.Sprintf("%s %s", rr.Reason, fmtBytesShort(rr.Bytes)))
				}
				detail := fmt.Sprintf("节点 %s 最近 1 小时新增未归属流量 %s（阈值 %s），原因：%s。未归属流量不会计入任何用户，请检查该节点的跳身份/规则配置。",
					node.Name, fmtBytesShort(delta), fmtBytesShort(threshold), strings.Join(parts, "、"))
				if s.sendBatchAlert("unattr_spike", node.ID, node.Name, detail) {
					st.Alerted = true
					st.AlertedAt = nowUnix
				}
			}
		} else if delta == 0 {
			if st.Alerted {
				if st.ZeroSince == 0 {
					st.ZeroSince = nowUnix
				} else if nowUnix-st.ZeroSince >= 3600 {
					detail := fmt.Sprintf("节点 %s 未归属流量已停止增长（最近 1 小时增量为 0）", node.Name)
					if s.sendBatchAlert("unattr_recovered", node.ID, node.Name, detail) {
						st.Alerted = false
						st.ZeroSince = 0
					}
				}
			}
		} else {
			// Below threshold but non-zero: growth stopped being an
			// incident; keep the alerted latch until the zero rule above
			// closes it, just reset the zero clock.
			st.ZeroSince = 0
		}
		if st != before {
			b, _ := json.Marshal(st)
			if err := db.SetAlertState(s.DB, key, string(b)); err != nil {
				log.Printf("batch-a: unattr state node %d: %v", node.ID, err)
			}
		}
	}
}

// ---------- 4. node traffic-pack alerts ----------

// packUsage returns a node's physical bytes in its current pack cycle
// and the cycle start. Only meaningful when TrafficPackBytes > 0.
func (s *Server) packUsage(node *db.Node, now time.Time) (int64, time.Time, error) {
	start := db.PackCycleStart(node.TrafficResetDay, now)
	used, err := db.NodePhysicalBetween(s.DB, node.ID, db.HourKeyOf(start), db.HourKeyOf(now.Add(time.Hour)))
	return used, start, err
}

type packAlertState struct {
	Cycle string `json:"cycle"` // cycle start day, business time
	Level int    `json:"level"` // 0 none, 80, 100
}

// scanPackAlerts fires the 80% and 100% pack alerts, once per level per
// cycle. State persists via alert_state and resets when the cycle key
// rolls over.
func (s *Server) scanPackAlerts(now time.Time) {
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		log.Printf("batch-a: pack scan list nodes: %v", err)
		return
	}
	for _, node := range nodes {
		if node == nil || node.TrafficPackBytes <= 0 || node.NodeType == "self" {
			continue
		}
		used, start, err := s.packUsage(node, now)
		if err != nil {
			log.Printf("batch-a: pack usage node %d: %v", node.ID, err)
			continue
		}
		cycleKey := start.Format("2006-01-02")
		key := fmt.Sprintf("pack|%d", node.ID)
		raw, _ := db.GetAlertState(s.DB, key)
		var st packAlertState
		if raw != "" {
			_ = json.Unmarshal([]byte(raw), &st)
		}
		if st.Cycle != cycleKey {
			st = packAlertState{Cycle: cycleKey}
		}
		pct := float64(used) / float64(node.TrafficPackBytes) * 100
		level := st.Level
		var event string
		switch {
		case pct >= 100 && st.Level < 100:
			level, event = 100, "node_pack_full"
		case pct >= 80 && st.Level < 80:
			level, event = 80, "node_pack_80"
		}
		if event != "" {
			detail := fmt.Sprintf("节点 %s 本周期已用物理流量 %s / 流量包 %s（%.1f%%，重置日每月 %s）。面板口径为节点物理量，以运营商账单为准。",
				node.Name, fmtBytesShort(used), fmtBytesShort(node.TrafficPackBytes), pct, packResetLabel(node.TrafficResetDay))
			if s.sendBatchAlert(event, node.ID, node.Name, detail) {
				st.Level = level
			}
		}
		b, _ := json.Marshal(st)
		if raw != string(b) {
			if err := db.SetAlertState(s.DB, key, string(b)); err != nil {
				log.Printf("batch-a: pack state node %d: %v", node.ID, err)
			}
		}
	}
}

func packResetLabel(day int) string {
	if day <= 0 {
		return "1 日（自然月）"
	}
	return fmt.Sprintf("%d 日", day)
}

// ---------- 2. admin daily customer report ----------

const dailyStoppedSnapshotKey = "daily_report_stopped_snapshot"

// buildDailyReport assembles the customer sections for the day
// containing now (business time): expiring, quota-high and anomaly
// lists, plus the current set of stopped (expired or over-quota,
// disabled) user IDs for snapshot diffing by the caller.
func (s *Server) buildDailyReport(now time.Time) (expiring, quotaHigh, anomaly []string, stopped []int64, err error) {
	loc := db.BusinessLocation()
	n := now.In(loc)
	users, err := db.ListUsers(s.DB)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	nowUnix := n.Unix()
	sevenDays := nowUnix + 7*86400
	for _, u := range users {
		if u == nil || u.Role != "user" {
			continue
		}
		if u.ExpiresAt.Valid && u.ExpiresAt.Int64 > nowUnix && u.ExpiresAt.Int64 <= sevenDays {
			days := int((u.ExpiresAt.Int64 - nowUnix + 86399) / 86400)
			expiring = append(expiring, fmt.Sprintf("%s（剩 %d 天，%s 到期）", u.Username, days, time.Unix(u.ExpiresAt.Int64, 0).In(loc).Format("01-02")))
		}
		if u.TrafficQuotaBytes > 0 && u.CycleBilled*5 >= u.TrafficQuotaBytes*4 {
			quotaHigh = append(quotaHigh, fmt.Sprintf("%s（已用 %s / 配额 %s，%.0f%%）", u.Username,
				fmtBytesShort(u.CycleBilled), fmtBytesShort(u.TrafficQuotaBytes),
				float64(u.CycleBilled)/float64(u.TrafficQuotaBytes)*100))
		}
		expired := u.ExpiresAt.Valid && u.ExpiresAt.Int64 <= nowUnix
		over := u.TrafficQuotaBytes > 0 && u.CycleBilled >= u.TrafficQuotaBytes
		if u.Disabled && (expired || over) {
			stopped = append(stopped, u.ID)
		}
	}
	// Anomaly: yesterday's billed per user vs quota share / 7-day average.
	dayStart := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	yFrom, yTo := db.HourKeyOf(dayStart.AddDate(0, 0, -1)), db.HourKeyOf(dayStart)
	pFrom := db.HourKeyOf(dayStart.AddDate(0, 0, -8))
	yday, err := db.UserBilledBetween(s.DB, yFrom, yTo)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	prev, err := db.UserBilledBetween(s.DB, pFrom, yFrom)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	byID := map[int64]*db.User{}
	for _, u := range users {
		if u != nil {
			byID[u.ID] = u
		}
	}
	ids := make([]int64, 0, len(yday))
	for id := range yday {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		u := byID[id]
		if u == nil || u.Role != "user" {
			continue
		}
		v := yday[id]
		avg := prev[id] / 7
		hitQuota := u.TrafficQuotaBytes > 0 && v*5 >= u.TrafficQuotaBytes
		hitAvg := avg > 0 && v >= 3*avg && v >= 1024*1024
		if hitQuota || hitAvg {
			anomaly = append(anomaly, fmt.Sprintf("%s（昨日 %s，近 7 日日均 %s）", u.Username, fmtBytesShort(v), fmtBytesShort(avg)))
		}
	}
	return expiring, quotaHigh, anomaly, stopped, nil
}

// renderDailyReport lays the four sections out in the fixed order:
// expiring, quota ≥80%, newly stopped today, yesterday anomaly.
func renderDailyReport(now time.Time, expiring, quotaHigh, stoppedToday, anomaly []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "客户日报 %s\n", now.Format("2006-01-02"))
	section := func(title string, items []string) {
		fmt.Fprintf(&b, "\n%s（%d）\n", title, len(items))
		if len(items) == 0 {
			b.WriteString("无\n")
			return
		}
		for _, it := range items {
			fmt.Fprintf(&b, "- %s\n", it)
		}
	}
	section("7 天内到期未续", expiring)
	section("本周期流量已用 ≥80%", quotaHigh)
	section("今日新增已停客户（已过期或已超额被停）", stoppedToday)
	section("昨日跑量异常（≥配额 20% 或 ≥近 7 日日均 3 倍且 ≥1MB）", anomaly)
	return strings.TrimRight(b.String(), "\n")
}

// runDailyReport builds the report, diffs the stopped set against the
// previous run's snapshot for section (c), sends ONE message when a
// channel exists, and always stores the report record (sent=false when
// no channel — never pretend it was delivered).
func (s *Server) runDailyReport(now time.Time) (*db.DailyReport, error) {
	expiring, quotaHigh, anomaly, stopped, err := s.buildDailyReport(now)
	if err != nil {
		return nil, err
	}
	// Section (c): newly stopped since the previous run. The first run
	// only establishes the baseline so a fresh install does not dump its
	// whole stopped history into day one.
	rawSnap, _ := db.GetAlertState(s.DB, dailyStoppedSnapshotKey)
	var stoppedToday []string
	if rawSnap != "" {
		var prev []int64
		_ = json.Unmarshal([]byte(rawSnap), &prev)
		prevSet := map[int64]bool{}
		for _, id := range prev {
			prevSet[id] = true
		}
		users, _ := db.ListUsers(s.DB)
		nameByID := map[int64]string{}
		for _, u := range users {
			if u != nil {
				nameByID[u.ID] = u.Username
			}
		}
		for _, id := range stopped {
			if !prevSet[id] {
				stoppedToday = append(stoppedToday, nameByID[id])
			}
		}
	}
	snap, _ := json.Marshal(stopped)
	_ = db.SetAlertState(s.DB, dailyStoppedSnapshotKey, string(snap))
	loc0 := db.BusinessLocation()
	body := renderDailyReport(now.In(loc0), expiring, quotaHigh, stoppedToday, anomaly)

	loc := db.BusinessLocation()
	day := now.In(loc).Format("2006-01-02")
	webhook, token, chat := s.alertChannels()
	channel := alertChannelName(webhook, token, chat)
	sent := false
	if channel != "" {
		sent = s.sendBatchAlert("daily_report", 0, "", body)
	}
	id, err := db.SaveDailyReport(s.DB, day, now.Unix(), sent, channel, body)
	if err != nil {
		return nil, err
	}
	return &db.DailyReport{ID: id, Day: day, CreatedAt: now.Unix(), Sent: sent, Channel: channel, Body: body}, nil
}

func (s *Server) dailyReportTime() (int, int) {
	v, _ := db.GetSetting(s.DB, "daily_report_time")
	parts := strings.Split(strings.TrimSpace(v), ":")
	if len(parts) == 2 {
		h, e1 := strconv.Atoi(parts[0])
		m, e2 := strconv.Atoi(parts[1])
		if e1 == nil && e2 == nil && h >= 0 && h <= 23 && m >= 0 && m <= 59 {
			return h, m
		}
	}
	return 9, 0
}

func (s *Server) dailyReportEnabled() bool {
	v, _ := db.GetSetting(s.DB, "daily_report_enabled")
	return strings.TrimSpace(v) != "0"
}

// ---------- API: daily reports ----------

func (s *Server) apiListDailyReports(w http.ResponseWriter, r *http.Request) {
	reports, err := db.ListDailyReports(s.DB, 30)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	webhook, token, chat := s.alertChannels()
	jsonOK(w, map[string]any{
		"reports":         reports,
		"channel_configured": alertChannelName(webhook, token, chat) != "",
		"report_time":     fmt.Sprintf("%02d:%02d", func() int { h, _ := s.dailyReportTime(); return h }(), func() int { _, m := s.dailyReportTime(); return m }()),
		"enabled":         s.dailyReportEnabled(),
	})
}

func (s *Server) apiRunDailyReport(w http.ResponseWriter, r *http.Request) {
	rep, err := s.runDailyReport(time.Now())
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if u := userFromCtx(r.Context()); u != nil {
		db.WriteAudit(s.DB, u.ID, "daily_report.run", rep.Day, "")
	}
	jsonOK(w, rep)
}

// apiBatchAScanNow is the operator/acceptance trigger for the periodic
// scans (unattributed + traffic pack) so they never need to wait an hour.
func (s *Server) apiBatchAScanNow(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	s.scanUnattrAlerts(now)
	s.scanPackAlerts(now)
	jsonOK(w, map[string]any{"ok": true, "at": now.Unix()})
}

// ---------- scheduler loop ----------

// batchALoop drives the batch-A periodic work: the daily report at its
// configured time, hourly unattributed scans (first run immediately
// after start) and per-minute traffic-pack scans.
func (s *Server) batchALoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	var lastUnattr time.Time
	for {
		select {
		case <-s.stopAlerts:
			return
		case <-ticker.C:
			now := time.Now()
			s.scanPackAlerts(now)
			if lastUnattr.IsZero() || now.Sub(lastUnattr) >= time.Hour {
				s.scanUnattrAlerts(now)
				lastUnattr = now
			}
			if s.dailyReportEnabled() {
				loc := db.BusinessLocation()
				n := now.In(loc)
				h, m := s.dailyReportTime()
				due := time.Date(n.Year(), n.Month(), n.Day(), h, m, 0, 0, loc)
				if !n.Before(due) {
					day := n.Format("2006-01-02")
					last, _ := db.GetAlertState(s.DB, "daily_report_last_day")
					if last != day {
						if _, err := s.runDailyReport(now); err != nil {
							log.Printf("batch-a: daily report: %v", err)
						} else {
							_ = db.SetAlertState(s.DB, "daily_report_last_day", day)
						}
					}
				}
			}
		}
	}
}
