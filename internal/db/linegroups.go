package db

import (
	"database/sql"
	"fmt"
	"time"
)

// LineGroup binds one rule to a set of candidate chains. Exactly one
// candidate is active; rules.via_node_ids always mirrors the active
// candidate so the data plane sees an ordinary rule.
type LineGroup struct {
	ID           int64  `json:"id"`
	RuleID       int64  `json:"rule_id"`
	OwnerID      int64  `json:"owner_id"`
	Name         string `json:"name"`
	Mode         string `json:"mode"` // auto | pinned
	ActiveChain  int64  `json:"active_chain"`
	LastSwitchAt int64  `json:"last_switch_at"`
	Drift        bool   `json:"drift"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

type LineGroupChain struct {
	ID         int64   `json:"id"`
	GroupID    int64   `json:"group_id"`
	Name       string  `json:"name"`
	ViaNodeIDs []int64 `json:"via_node_ids"`
	Sort       int     `json:"sort"`
	LastScore  *int    `json:"last_score"` // nil = never measured
	LastGrade  string  `json:"last_grade"` // smooth|normal|congested|down|unknown
	Coarse     bool    `json:"coarse"`
	LastEvalAt int64   `json:"last_eval_at"`
	CreatedAt  int64   `json:"created_at"`
}

// SegQuality is the current-state quality cache for one segment. A segment
// is an ordered node pair (from -> to); the exit leg uses to_node_id = 0 and
// carries the exit host:port in Target.
type SegQuality struct {
	FromNodeID  int64   `json:"from_node_id"`
	ToNodeID    int64   `json:"to_node_id"`
	Target      string  `json:"target"`
	EwmaMs      float64 `json:"ewma_ms"`
	BaselineMs  float64 `json:"baseline_ms"`
	FailRate    float64 `json:"fail_rate"`
	JitterMs    float64 `json:"jitter_ms"`
	Samples     int     `json:"samples"`
	LastOKAt    int64   `json:"last_ok_at"`
	LastProbeAt int64   `json:"last_probe_at"`
}

type SwitchLogEntry struct {
	ID        int64  `json:"id"`
	GroupID   int64  `json:"group_id"`
	RuleID    int64  `json:"rule_id"`
	FromChain *int64 `json:"from_chain"`
	ToChain   int64  `json:"to_chain"`
	Reason    string `json:"reason"` // hard_fail|quality|manual|rollback
	Detail    string `json:"detail"`
	Actor     string `json:"actor"`
	Result    string `json:"result"` // pending|applied|degraded|failed_rolled_back
	At        int64  `json:"at"`
}

func scanLineGroup(r rowScanner) (*LineGroup, error) {
	g := &LineGroup{}
	var drift int
	if err := r.Scan(&g.ID, &g.RuleID, &g.OwnerID, &g.Name, &g.Mode, &g.ActiveChain,
		&g.LastSwitchAt, &drift, &g.CreatedAt, &g.UpdatedAt); err != nil {
		return nil, err
	}
	g.Drift = drift != 0
	return g, nil
}

const lineGroupCols = `id, rule_id, owner_id, name, mode, active_chain, last_switch_at, drift, created_at, updated_at`

func GetLineGroupByRule(d DBTX, ruleID int64) (*LineGroup, error) {
	return scanLineGroup(d.QueryRow(`SELECT `+lineGroupCols+` FROM line_groups WHERE rule_id=?`, ruleID))
}

func GetLineGroup(d DBTX, id int64) (*LineGroup, error) {
	return scanLineGroup(d.QueryRow(`SELECT `+lineGroupCols+` FROM line_groups WHERE id=?`, id))
}

func ListLineGroups(d DBTX) ([]*LineGroup, error) {
	return queryAll(d, `SELECT `+lineGroupCols+` FROM line_groups ORDER BY id`, scanLineGroup)
}

func ListLineGroupsByOwner(d DBTX, ownerID int64) ([]*LineGroup, error) {
	return queryAll(d, `SELECT `+lineGroupCols+` FROM line_groups WHERE owner_id=? ORDER BY id`, scanLineGroup, ownerID)
}

// LineGroupSummaries returns rule_id -> group for badge rendering in rule
// lists (one query for the whole page).
func LineGroupSummaries(d DBTX) (map[int64]*LineGroup, error) {
	groups, err := ListLineGroups(d)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*LineGroup, len(groups))
	for _, g := range groups {
		out[g.RuleID] = g
	}
	return out, nil
}

func scanLineGroupChain(r rowScanner) (*LineGroupChain, error) {
	c := &LineGroupChain{}
	var vias string
	var score sql.NullInt64
	var coarse int
	if err := r.Scan(&c.ID, &c.GroupID, &c.Name, &vias, &c.Sort, &score, &c.LastGrade,
		&coarse, &c.LastEvalAt, &c.CreatedAt); err != nil {
		return nil, err
	}
	c.ViaNodeIDs = decodeViaNodeIDs(vias)
	if score.Valid {
		v := int(score.Int64)
		c.LastScore = &v
	}
	c.Coarse = coarse != 0
	return c, nil
}

const lineGroupChainCols = `id, group_id, name, via_node_ids, sort, last_score, last_grade, coarse, last_eval_at, created_at`

func ListLineGroupChains(d DBTX, groupID int64) ([]*LineGroupChain, error) {
	return queryAll(d, `SELECT `+lineGroupChainCols+` FROM line_group_chains WHERE group_id=? ORDER BY sort, id`, scanLineGroupChain, groupID)
}

func GetLineGroupChain(d DBTX, id int64) (*LineGroupChain, error) {
	return scanLineGroupChain(d.QueryRow(`SELECT `+lineGroupChainCols+` FROM line_group_chains WHERE id=?`, id))
}

// CreateLineGroupWithChains inserts the group and its candidates in the
// caller's transaction; chains[activeIdx] becomes the active candidate.
// Returns the group id and the chain ids in input order.
func CreateLineGroupWithChains(tx DBTX, ruleID, ownerID int64, name string, chains []struct {
	Name string
	Vias []int64
}, activeIdx int) (int64, []int64, error) {
	ts := now()
	res, err := tx.Exec(`INSERT INTO line_groups(rule_id, owner_id, name, mode, active_chain, last_switch_at, drift, created_at, updated_at)
		VALUES (?,?,?, 'auto', 0, 0, 0, ?, ?)`, ruleID, ownerID, name, ts, ts)
	if err != nil {
		return 0, nil, err
	}
	gid, err := res.LastInsertId()
	if err != nil {
		return 0, nil, err
	}
	ids := make([]int64, len(chains))
	for i, c := range chains {
		r2, err := tx.Exec(`INSERT INTO line_group_chains(group_id, name, via_node_ids, sort, last_grade, created_at)
			VALUES (?,?,?,?, 'unknown', ?)`, gid, c.Name, encodeViaNodeIDs(c.Vias), i, ts)
		if err != nil {
			return 0, nil, err
		}
		ids[i], err = r2.LastInsertId()
		if err != nil {
			return 0, nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE line_groups SET active_chain=? WHERE id=?`, ids[activeIdx], gid); err != nil {
		return 0, nil, err
	}
	return gid, ids, nil
}

func AddLineGroupChain(tx DBTX, groupID int64, name string, vias []int64, sort int) (int64, error) {
	res, err := tx.Exec(`INSERT INTO line_group_chains(group_id, name, via_node_ids, sort, last_grade, created_at)
		VALUES (?,?,?,?, 'unknown', ?)`, groupID, name, encodeViaNodeIDs(vias), sort, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func DeleteLineGroupChain(tx DBTX, chainID int64) error {
	_, err := tx.Exec(`DELETE FROM line_group_chains WHERE id=?`, chainID)
	return err
}

func DeleteLineGroup(tx DBTX, groupID int64) error {
	if _, err := tx.Exec(`DELETE FROM line_group_chains WHERE group_id=?`, groupID); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM line_groups WHERE id=?`, groupID)
	return err
}

func UpdateLineGroupMode(tx DBTX, groupID int64, mode string) error {
	_, err := tx.Exec(`UPDATE line_groups SET mode=?, updated_at=? WHERE id=?`, mode, now(), groupID)
	return err
}

func UpdateLineGroupName(tx DBTX, groupID int64, name string) error {
	_, err := tx.Exec(`UPDATE line_groups SET name=?, updated_at=? WHERE id=?`, name, now(), groupID)
	return err
}

// SetLineGroupActive moves the active pointer and stamps the dwell/cooldown
// clock. Called inside the same transaction that regenerates the rule.
func SetLineGroupActive(tx DBTX, groupID, chainID, at int64) error {
	_, err := tx.Exec(`UPDATE line_groups SET active_chain=?, last_switch_at=?, drift=0, updated_at=? WHERE id=?`,
		chainID, at, at, groupID)
	return err
}

func SetLineGroupDrift(tx DBTX, groupID int64, drift bool) error {
	v := 0
	if drift {
		v = 1
	}
	_, err := tx.Exec(`UPDATE line_groups SET drift=?, updated_at=? WHERE id=?`, v, now(), groupID)
	return err
}

func UpdateChainScore(tx DBTX, chainID int64, score *int, grade string, coarse bool, at int64) error {
	c := 0
	if coarse {
		c = 1
	}
	_, err := tx.Exec(`UPDATE line_group_chains SET last_score=?, last_grade=?, coarse=?, last_eval_at=? WHERE id=?`,
		score, grade, c, at, chainID)
	return err
}

// --- Segment quality ---

func scanSegQuality(r rowScanner) (*SegQuality, error) {
	q := &SegQuality{}
	if err := r.Scan(&q.FromNodeID, &q.ToNodeID, &q.Target, &q.EwmaMs, &q.BaselineMs,
		&q.FailRate, &q.JitterMs, &q.Samples, &q.LastOKAt, &q.LastProbeAt); err != nil {
		return nil, err
	}
	return q, nil
}

const segQualityCols = `from_node_id, to_node_id, target, ewma_ms, baseline_ms, fail_rate, jitter_ms, samples, last_ok_at, last_probe_at`

func GetSegQuality(d DBTX, from, to int64, target string) (*SegQuality, error) {
	q, err := scanSegQuality(d.QueryRow(`SELECT `+segQualityCols+` FROM seg_quality WHERE from_node_id=? AND to_node_id=? AND target=?`, from, to, target))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return q, err
}

func ListSegQuality(d DBTX) ([]*SegQuality, error) {
	return queryAll(d, `SELECT `+segQualityCols+` FROM seg_quality`, scanSegQuality)
}

func UpsertSegQuality(tx DBTX, q *SegQuality) error {
	_, err := tx.Exec(`INSERT INTO seg_quality(from_node_id, to_node_id, target, ewma_ms, baseline_ms, fail_rate, jitter_ms, samples, last_ok_at, last_probe_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(from_node_id, to_node_id, target) DO UPDATE SET
		  ewma_ms=excluded.ewma_ms, baseline_ms=excluded.baseline_ms, fail_rate=excluded.fail_rate,
		  jitter_ms=excluded.jitter_ms, samples=excluded.samples, last_ok_at=excluded.last_ok_at,
		  last_probe_at=excluded.last_probe_at`,
		q.FromNodeID, q.ToNodeID, q.Target, q.EwmaMs, q.BaselineMs, q.FailRate, q.JitterMs, q.Samples, q.LastOKAt, q.LastProbeAt)
	return err
}

// UpsertSegQualityHist accumulates one 5-minute bucket row (weighted merge
// with any samples already recorded in the same bucket).
func UpsertSegQualityHist(tx DBTX, bucket, from, to int64, target string, avgMs, failPct float64, samples int) error {
	existing, err := scanSegQualityHist(tx.QueryRow(
		`SELECT avg_ms, fail_pct, samples FROM seg_quality_hist WHERE bucket=? AND from_node_id=? AND to_node_id=? AND target=?`,
		bucket, from, to, target))
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if existing != nil {
		total := existing.samples + samples
		if total > 0 {
			avgMs = (existing.avgMs*float64(existing.samples) + avgMs*float64(samples)) / float64(total)
			failPct = (existing.failPct*float64(existing.samples) + failPct*float64(samples)) / float64(total)
		}
		samples = total
	}
	_, err = tx.Exec(`INSERT INTO seg_quality_hist(bucket, from_node_id, to_node_id, target, avg_ms, fail_pct, samples)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(bucket, from_node_id, to_node_id, target) DO UPDATE SET
		  avg_ms=excluded.avg_ms, fail_pct=excluded.fail_pct, samples=excluded.samples`,
		bucket, from, to, target, avgMs, failPct, samples)
	return err
}

// SegQualityHistRow is one exported 5-minute history bucket for a segment.
type SegQualityHistRow struct {
	Bucket  int64   `json:"bucket"`
	AvgMs   float64 `json:"avg_ms"`
	FailPct float64 `json:"fail_pct"`
	Samples int     `json:"samples"`
}

// ListSegQualityHist returns a segment's history buckets at or after
// sinceBucket, oldest first.
func ListSegQualityHist(d DBTX, from, to int64, target string, sinceBucket int64) ([]SegQualityHistRow, error) {
	rows, err := d.Query(`SELECT bucket, avg_ms, fail_pct, samples FROM seg_quality_hist
		WHERE from_node_id=? AND to_node_id=? AND target=? AND bucket>=? ORDER BY bucket ASC`,
		from, to, target, sinceBucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SegQualityHistRow{}
	for rows.Next() {
		var r SegQualityHistRow
		if err := rows.Scan(&r.Bucket, &r.AvgMs, &r.FailPct, &r.Samples); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type segHistRow struct {
	avgMs   float64
	failPct float64
	samples int
}

func scanSegQualityHist(r rowScanner) (*segHistRow, error) {
	h := &segHistRow{}
	if err := r.Scan(&h.avgMs, &h.failPct, &h.samples); err != nil {
		return nil, err
	}
	return h, nil
}

// --- Switch log ---

func InsertSwitchLog(tx DBTX, e *SwitchLogEntry) (int64, error) {
	var from any
	if e.FromChain != nil {
		from = *e.FromChain
	}
	res, err := tx.Exec(`INSERT INTO chain_switch_log(group_id, rule_id, from_chain, to_chain, reason, detail, actor, result, at)
		VALUES (?,?,?,?,?,?,?,?,?)`, e.GroupID, e.RuleID, from, e.ToChain, e.Reason, e.Detail, e.Actor, e.Result, e.At)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func UpdateSwitchLogResult(tx DBTX, id int64, result, detail string) error {
	_, err := tx.Exec(`UPDATE chain_switch_log SET result=?, detail=? WHERE id=?`, result, detail, id)
	return err
}

// LineGroupBadge is the one-query badge projection for rule lists.
type LineGroupBadge struct {
	RuleID         int64
	GroupID        int64
	Mode           string
	Drift          bool
	ActiveGrade    string
	CandidateCount int
}

// ListLineGroupBadges returns every group's badge row in a single query so
// rule-list handlers never do per-rule lookups.
func ListLineGroupBadges(d DBTX) ([]*LineGroupBadge, error) {
	rows, err := d.Query(`SELECT g.rule_id, g.id, g.mode, g.drift,
		COALESCE((SELECT last_grade FROM line_group_chains WHERE id=g.active_chain), 'unknown'),
		(SELECT COUNT(*) FROM line_group_chains WHERE group_id=g.id)
		FROM line_groups g`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*LineGroupBadge
	for rows.Next() {
		b := &LineGroupBadge{}
		var drift int
		if err := rows.Scan(&b.RuleID, &b.GroupID, &b.Mode, &drift, &b.ActiveGrade, &b.CandidateCount); err != nil {
			return nil, err
		}
		b.Drift = drift != 0
		out = append(out, b)
	}
	return out, rows.Err()
}

func scanSwitchLog(r rowScanner) (*SwitchLogEntry, error) {
	e := &SwitchLogEntry{}
	var from sql.NullInt64
	if err := r.Scan(&e.ID, &e.GroupID, &e.RuleID, &from, &e.ToChain, &e.Reason, &e.Detail, &e.Actor, &e.Result, &e.At); err != nil {
		return nil, err
	}
	if from.Valid {
		e.FromChain = &from.Int64
	}
	return e, nil
}

const switchLogCols = `id, group_id, rule_id, from_chain, to_chain, reason, detail, actor, result, at`

func ListSwitchLog(d DBTX, groupID int64, limit int) ([]*SwitchLogEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	return queryAll(d, `SELECT `+switchLogCols+` FROM chain_switch_log WHERE group_id=? ORDER BY at DESC, id DESC LIMIT ?`,
		scanSwitchLog, groupID, limit)
}

func LatestSwitchLog(d DBTX, groupID int64) (*SwitchLogEntry, error) {
	e, err := scanSwitchLog(d.QueryRow(`SELECT `+switchLogCols+` FROM chain_switch_log WHERE group_id=? ORDER BY at DESC, id DESC LIMIT 1`, groupID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return e, err
}

// CountSwitchesSince counts executed switches (any reason) at/after ts —
// the global rate limiter's input.
func CountSwitchesSince(d DBTX, ts int64) (int, error) {
	return count(d, `SELECT COUNT(*) FROM chain_switch_log WHERE at>=? AND result<>'pending'`, ts)
}

// CountGroupQualitySwitchesSince counts one group's quality switches in a
// window — the circuit breaker's input.
func CountGroupQualitySwitchesSince(d DBTX, groupID, ts int64) (int, error) {
	return count(d, `SELECT COUNT(*) FROM chain_switch_log WHERE group_id=? AND reason='quality' AND at>=?`, groupID, ts)
}

// RuleTrafficToday returns up+down bytes from the last-hop ledger for the
// calendar day containing ts (Asia/Shanghai day keys, the ledger's own
// convention). Rules absent from the map had no traffic rows today.
func RuleTrafficToday(d DBTX, ts int64) (map[int64]int64, error) {
	day := dayKey(time.Unix(ts, 0))
	rows, err := d.Query(`SELECT rule_id, COALESCE(SUM(up+down),0) FROM traffic
		WHERE substr(hour,1,10)=? AND hour<>? GROUP BY rule_id`, day, exitBytesSummaryHour)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var rid, total int64
		if err := rows.Scan(&rid, &total); err != nil {
			return nil, err
		}
		out[rid] = total
	}
	return out, rows.Err()
}

// RuleTrafficRecent returns up+down bytes in the trailing window of whole
// hours ending at the current hour (approximation of "last N minutes" on the
// hourly ledger; used only for the rate-full display flag).
func RuleTrafficRecent(d DBTX, ts int64, hours int) (map[int64]int64, error) {
	if hours < 1 {
		hours = 1
	}
	start := hourKey(time.Unix(ts, 0).Add(-time.Duration(hours-1) * time.Hour))
	rows, err := d.Query(`SELECT rule_id, COALESCE(SUM(up+down),0) FROM traffic
		WHERE hour>=? AND hour<>? GROUP BY rule_id`, start, exitBytesSummaryHour)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var rid, total int64
		if err := rows.Scan(&rid, &total); err != nil {
			return nil, err
		}
		out[rid] = total
	}
	return out, rows.Err()
}

// SwitchExclusionReason mirrors ActiveRuleHopsForPush's excluded set for a
// single rule as it would look AFTER switching to a candidate whose physical
// hops carry the given via_node_id segments. It answers the auto-switch
// precheck question "would this rule still be pushed if we switched?" —
// switching into the excluded set would silently take the rule offline.
// Returns "" when the rule would be pushed. All reads run on the caller's
// DBTX so the check shares the switch transaction (audit C1 discipline).
func SwitchExclusionReason(d DBTX, r *Rule, hopViaIDs []int64) (string, error) {
	if r.Disabled {
		return "规则已停用", nil
	}
	if !r.OwnerID.Valid {
		return "", nil // ownerless rules are excluded only when disabled
	}
	owner := r.OwnerID.Int64
	var uDisabled int
	var uExpires, uQuota, uBilled int64
	err := d.QueryRow(`SELECT disabled, COALESCE(expires_at,0), traffic_quota_bytes, cycle_billed FROM users WHERE id=?`, owner).
		Scan(&uDisabled, &uExpires, &uQuota, &uBilled)
	if err == sql.ErrNoRows {
		return "规则归属用户不存在", nil
	}
	if err != nil {
		return "", err
	}
	nowTs := now()
	if uDisabled != 0 {
		return "规则归属用户已被停用", nil
	}
	if uExpires > 0 && uExpires < nowTs {
		return "规则归属用户已到期", nil
	}
	if uQuota > 0 && uBilled >= uQuota {
		return "用户账号流量配额已用尽", nil
	}
	seen := map[int64]bool{}
	for _, via := range hopViaIDs {
		if via == 0 || seen[via] {
			continue
		}
		seen[via] = true
		var gQuota, gRaw int64
		err := d.QueryRow(`SELECT traffic_quota_bytes, cycle_raw FROM user_nodes WHERE user_id=? AND node_id=?`, owner, via).
			Scan(&gQuota, &gRaw)
		if err == sql.ErrNoRows {
			// The push CTE joins user_nodes, so a missing grant row does
			// NOT exclude by itself (revocation deletes the rules
			// instead). Grant existence for a switch target is a separate
			// edit-path check in the executor.
			continue
		}
		if err != nil {
			return "", err
		}
		if gQuota > 0 && gRaw >= gQuota {
			return fmt.Sprintf("节点 %d 的线路配额已用尽", via), nil
		}
	}
	rows, err := d.Query(`SELECT quota_bytes, cycle_raw, present, expires_at FROM user_landing_exits WHERE user_id=? AND host=? AND port=?`,
		owner, r.ExitHost, r.ExitPort)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var q, raw, exp int64
		var present int
		if err := rows.Scan(&q, &raw, &present, &exp); err != nil {
			return "", err
		}
		if present == 1 && q > 0 && raw >= q {
			return "落地出口配额已用尽", nil
		}
		if exp > 0 && exp <= nowTs {
			return "落地出口已到期", nil
		}
	}
	return "", rows.Err()
}

// ViasEqual reports whether two via lists are identical including order.
func ViasEqual(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ViasKey is the canonical string form of a via list (same encoding as the
// rules table) for set membership tests.
func ViasKey(ids []int64) string { return encodeViaNodeIDs(ids) }
