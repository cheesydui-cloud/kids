package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"nft/internal/db"
)

// ---------------------------------------------------------------------------
// Line-group + topology HTTP API. Admin handlers (admin=true) may touch any
// group; user handlers are restricted to groups on their own rules. All
// mutations funnel into the same validation and executor the engine uses,
// so the UI can never bypass the switch prechecks.
// ---------------------------------------------------------------------------

type lgChainView struct {
	ID          int64         `json:"id"`
	ViaNodeIDs  []int64       `json:"via_node_ids"`
	ViaNames    []string      `json:"via_names"`
	Label       string        `json:"label"`
	IsActive    bool          `json:"is_active"`
	Score       *int          `json:"score"`
	Grade       string        `json:"grade"`
	Coarse      bool          `json:"coarse"`
	LastEvalAt  int64         `json:"last_eval_at"`
	Feasible    bool          `json:"feasible"`
	BlockReason string        `json:"block_reason,omitempty"`
	Segments    []segEvalView `json:"segments"`
}

type lgView struct {
	ID             int64         `json:"id"`
	RuleID         int64         `json:"rule_id"`
	RuleName       string        `json:"rule_name"`
	OwnerID        *int64        `json:"owner_id"`
	OwnerName      string        `json:"owner_name,omitempty"`
	Name           string        `json:"name"`
	Mode           string        `json:"mode"`
	Drift          bool          `json:"drift"`
	SuppressReason string        `json:"suppress_reason,omitempty"`
	ActiveChain    int64         `json:"active_chain"`
	LastSwitchAt   int64         `json:"last_switch_at"`
	Proto          string        `json:"proto"`
	Exit           string        `json:"exit"`
	EntryNodeID    int64         `json:"entry_node_id"`
	EntryName      string        `json:"entry_name"`
	RateFull       bool          `json:"rate_full"`
	Chains         []lgChainView `json:"chains"`
}

func chainLabel(r *db.Rule, vias []int64, nodeByID map[int64]*db.Node) string {
	parts := make([]string, 0, len(vias)+2)
	if n := nodeByID[r.NodeID]; n != nil {
		parts = append(parts, n.Name)
	} else {
		parts = append(parts, fmt.Sprintf("#%d", r.NodeID))
	}
	for _, v := range vias {
		if v == 0 {
			parts = append(parts, "直连")
			continue
		}
		if n := nodeByID[v]; n != nil {
			parts = append(parts, n.Name)
		} else {
			parts = append(parts, fmt.Sprintf("#%d", v))
		}
	}
	parts = append(parts, net.JoinHostPort(r.ExitHost, strconv.Itoa(r.ExitPort)))
	return strings.Join(parts, " → ")
}

// rateFullNow reports the display-only "running at the rate limit" hint:
// the rule's trailing-hour average throughput against the smallest
// positive per-node rate grant the owner holds on the active chain.
func (s *Server) rateFullNow(r *db.Rule) bool {
	if !r.OwnerID.Valid {
		return false
	}
	owner := r.OwnerID.Int64
	nodes := append([]int64{r.NodeID}, r.ViaNodeIDs...)
	var minRate int64
	for _, nid := range nodes {
		if nid == 0 {
			continue
		}
		g, err := db.GetNodeGrant(s.DB, owner, nid)
		if err != nil || g == nil || g.RateMbps <= 0 {
			continue
		}
		if minRate == 0 || g.RateMbps < minRate {
			minRate = g.RateMbps
		}
	}
	if minRate == 0 {
		return false
	}
	recentByRule, err := db.RuleTrafficRecent(s.DB, time.Now().Unix(), 1)
	if err != nil {
		return false
	}
	avgMbps := float64(recentByRule[r.ID]) * 8 / 3600 / 1e6
	return avgMbps >= 0.9*float64(minRate)
}

// buildLGView evaluates a group live (same evaluation the engine persists)
// so the UI, the engine and the switch log always agree on numbers.
func (s *Server) buildLGView(g *db.LineGroup, nodeByID map[int64]*db.Node, userByID map[int64]*db.User, segCache map[segRef]*db.SegQuality) (*lgView, error) {
	r, err := db.GetRule(s.DB, g.RuleID)
	if err != nil || r == nil {
		return nil, fmt.Errorf("线路组所属规则不存在")
	}
	chains, err := db.ListLineGroupChains(s.DB, g.ID)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	v := &lgView{
		ID: g.ID, RuleID: g.RuleID, RuleName: r.Name, Name: g.Name, Mode: g.Mode,
		Drift: g.Drift, ActiveChain: g.ActiveChain, LastSwitchAt: g.LastSwitchAt,
		Proto: r.Proto, Exit: net.JoinHostPort(r.ExitHost, strconv.Itoa(r.ExitPort)),
		EntryNodeID: r.NodeID, SuppressReason: s.asw().suppressOf(g.ID),
		RateFull: s.rateFullNow(r),
	}
	if n := nodeByID[r.NodeID]; n != nil {
		v.EntryName = n.Name
	}
	if r.OwnerID.Valid {
		oid := r.OwnerID.Int64
		v.OwnerID = &oid
		if u := userByID[oid]; u != nil {
			v.OwnerName = u.Username
		}
	}
	for _, c := range chains {
		ev := s.evaluateChain(r, c, nodeByID, segCache, now)
		cv := lgChainView{
			ID: c.ID, ViaNodeIDs: c.ViaNodeIDs, IsActive: c.ID == g.ActiveChain,
			Score: ev.Score, Grade: ev.Grade, Coarse: ev.Coarse, LastEvalAt: c.LastEvalAt,
			Feasible: ev.Feasible, BlockReason: ev.BlockReason, Segments: ev.Segs,
		}
		if cv.Segments == nil {
			cv.Segments = []segEvalView{}
		}
		for _, via := range c.ViaNodeIDs {
			if via == 0 {
				cv.ViaNames = append(cv.ViaNames, "直连")
			} else if n := nodeByID[via]; n != nil {
				cv.ViaNames = append(cv.ViaNames, n.Name)
			} else {
				cv.ViaNames = append(cv.ViaNames, fmt.Sprintf("#%d", via))
			}
		}
		if cv.ViaNames == nil {
			cv.ViaNames = []string{}
		}
		if cv.ViaNodeIDs == nil {
			cv.ViaNodeIDs = []int64{}
		}
		cv.Label = chainLabel(r, c.ViaNodeIDs, nodeByID)
		v.Chains = append(v.Chains, cv)
	}
	if v.Chains == nil {
		v.Chains = []lgChainView{}
	}
	return v, nil
}

func (s *Server) lgContext() (map[int64]*db.Node, map[int64]*db.User, map[segRef]*db.SegQuality, error) {
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		return nil, nil, nil, err
	}
	s.reconcileNodeOnline(nodes)
	users, err := db.ListUsers(s.DB)
	if err != nil {
		return nil, nil, nil, err
	}
	segCache := map[segRef]*db.SegQuality{}
	if rows, err := db.ListSegQuality(s.DB); err == nil {
		for _, q := range rows {
			segCache[segRef{From: q.FromNodeID, To: q.ToNodeID, Target: q.Target}] = q
		}
	}
	return buildMap(nodes, func(n *db.Node) int64 { return n.ID }),
		buildMap(users, func(u *db.User) int64 { return u.ID }), segCache, nil
}

// loadGroupForActor resolves a group and enforces ownership for user calls.
func (s *Server) loadGroupForActor(w http.ResponseWriter, r *http.Request, admin bool) (*db.LineGroup, *db.Rule, bool) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return nil, nil, false
	}
	g, err := db.GetLineGroup(s.DB, id)
	if err != nil || g == nil {
		jsonErr(w, http.StatusNotFound, "线路组不存在")
		return nil, nil, false
	}
	rule, err := db.GetRule(s.DB, g.RuleID)
	if err != nil || rule == nil {
		jsonErr(w, http.StatusNotFound, "线路组所属规则不存在")
		return nil, nil, false
	}
	if !admin {
		u := userFromCtx(r.Context())
		if u == nil || !rule.OwnerID.Valid || rule.OwnerID.Int64 != u.ID {
			jsonErr(w, http.StatusNotFound, "线路组不存在")
			return nil, nil, false
		}
	}
	return g, rule, true
}

func actorOf(r *http.Request, admin bool) string {
	u := userFromCtx(r.Context())
	if u == nil {
		return "system"
	}
	if admin {
		return fmt.Sprintf("admin:%d", u.ID)
	}
	return fmt.Sprintf("user:%d", u.ID)
}

// validateCandidate runs the same expansion the rule-edit path runs, so a
// candidate that cannot expand can never enter a group.
func (s *Server) validateCandidate(rule *db.Rule, vias []int64) error {
	for _, v := range vias {
		if v == rule.NodeID {
			return fmt.Errorf("候选链不能包含入口节点自身")
		}
	}
	_, _, err := s.hopsForChain(rule.NodeID, vias, "", "")
	return err
}

// --- group CRUD -------------------------------------------------------------

func (s *Server) apiCreateLineGroup(w http.ResponseWriter, r *http.Request, admin bool) {
	var body struct {
		RuleID int64     `json:"rule_id"`
		Name   string    `json:"name"`
		Chains [][]int64 `json:"chains"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	rule, err := db.GetRule(s.DB, body.RuleID)
	if err != nil || rule == nil {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if !admin {
		u := userFromCtx(r.Context())
		if u == nil || !rule.OwnerID.Valid || rule.OwnerID.Int64 != u.ID {
			jsonErr(w, http.StatusNotFound, "规则不存在")
			return
		}
	}
	cfg := s.autoswitchCfg()
	if len(body.Chains) < 2 {
		jsonErr(w, http.StatusBadRequest, "线路组至少需要 2 条候选链")
		return
	}
	if len(body.Chains) > cfg.MaxChains {
		jsonErr(w, http.StatusBadRequest, fmt.Sprintf("候选链最多 %d 条", cfg.MaxChains))
		return
	}
	// The current chain must be one of the candidates (it becomes the
	// active one); prepend it when the caller omitted it and there is room.
	currentVias := s.currentLogicalVias(rule)
	hasCurrent := false
	seen := map[string]bool{}
	for _, c := range body.Chains {
		if db.ViasEqual(c, currentVias) {
			hasCurrent = true
		}
		k := db.ViasKey(c)
		if seen[k] {
			jsonErr(w, http.StatusBadRequest, "候选链有重复")
			return
		}
		seen[k] = true
	}
	if !hasCurrent {
		if len(body.Chains) >= cfg.MaxChains {
			jsonErr(w, http.StatusBadRequest, "候选已满且未包含当前链，无法建组")
			return
		}
		body.Chains = append([][]int64{append([]int64{}, currentVias...)}, body.Chains...)
	}
	for _, c := range body.Chains {
		if err := s.validateCandidate(rule, c); err != nil {
			jsonErr(w, http.StatusBadRequest, "候选链不可行："+err.Error())
			return
		}
	}
	if existing, err := db.GetLineGroupByRule(s.DB, rule.ID); err == nil && existing != nil {
		jsonErr(w, http.StatusConflict, "该规则已在线路组中")
		return
	}
	chainArgs := make([]struct {
		Name string
		Vias []int64
	}, len(body.Chains))
	activeIdx := 0
	for i, c := range body.Chains {
		chainArgs[i] = struct {
			Name string
			Vias []int64
		}{Name: "", Vias: c}
		if db.ViasEqual(c, currentVias) {
			activeIdx = i
		}
	}
	var ownerID int64
	if rule.OwnerID.Valid {
		ownerID = rule.OwnerID.Int64
	}
	gid, _, err := db.CreateLineGroupWithChains(s.DB, rule.ID, ownerID, strings.TrimSpace(body.Name), chainArgs, activeIdx)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.respondGroup(w, gid, admin)
}

func (s *Server) respondGroup(w http.ResponseWriter, groupID int64, admin bool) {
	g, err := db.GetLineGroup(s.DB, groupID)
	if err != nil || g == nil {
		jsonErr(w, http.StatusNotFound, "线路组不存在")
		return
	}
	nodeByID, userByID, segCache, err := s.lgContext()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	v, err := s.buildLGView(g, nodeByID, userByID, segCache)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"group": v})
}

func (s *Server) apiGetLineGroup(w http.ResponseWriter, r *http.Request, admin bool) {
	g, _, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	s.respondGroup(w, g.ID, admin)
}

func (s *Server) apiUpdateLineGroup(w http.ResponseWriter, r *http.Request, admin bool) {
	g, _, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	var body struct {
		Name *string `json:"name"`
		Mode *string `json:"mode"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	if body.Name != nil {
		if err := db.UpdateLineGroupName(s.DB, g.ID, strings.TrimSpace(*body.Name)); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.Mode != nil {
		if *body.Mode != "auto" && *body.Mode != "pinned" {
			jsonErr(w, http.StatusBadRequest, "mode 只能是 auto 或 pinned")
			return
		}
		if err := db.UpdateLineGroupMode(s.DB, g.ID, *body.Mode); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.respondGroup(w, g.ID, admin)
}

func (s *Server) apiAddLineGroupChain(w http.ResponseWriter, r *http.Request, admin bool) {
	g, rule, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	var body struct {
		ViaNodeIDs []int64 `json:"via_node_ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	cfg := s.autoswitchCfg()
	chains, err := db.ListLineGroupChains(s.DB, g.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(chains) >= cfg.MaxChains {
		jsonErr(w, http.StatusBadRequest, fmt.Sprintf("候选链最多 %d 条", cfg.MaxChains))
		return
	}
	for _, c := range chains {
		if db.ViasEqual(c.ViaNodeIDs, body.ViaNodeIDs) {
			jsonErr(w, http.StatusBadRequest, "该候选链已存在")
			return
		}
	}
	if err := s.validateCandidate(rule, body.ViaNodeIDs); err != nil {
		jsonErr(w, http.StatusBadRequest, "候选链不可行："+err.Error())
		return
	}
	if _, err := db.AddLineGroupChain(s.DB, g.ID, "", body.ViaNodeIDs, len(chains)); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.respondGroup(w, g.ID, admin)
}

func (s *Server) apiDeleteLineGroupChain(w http.ResponseWriter, r *http.Request, admin bool) {
	g, _, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	chainID, err := urlParamInt64(r, "chainID")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad chain id")
		return
	}
	// Serialize with the switch executor: the active-chain check below
	// must not race a switch moving the pointer onto this chain.
	lock := s.asw().groupLock(g.ID)
	lock.Lock()
	defer lock.Unlock()
	if fresh, err := db.GetLineGroup(s.DB, g.ID); err == nil && fresh != nil {
		g = fresh
	}
	chains, err := db.ListLineGroupChains(s.DB, g.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(chains) <= 2 {
		jsonErr(w, http.StatusBadRequest, "线路组至少保留 2 条候选链")
		return
	}
	if chainID == g.ActiveChain {
		jsonErr(w, http.StatusBadRequest, "不能删除当前生效的候选链，请先切换到其它链")
		return
	}
	found := false
	for _, c := range chains {
		if c.ID == chainID {
			found = true
		}
	}
	if !found {
		jsonErr(w, http.StatusNotFound, "候选链不存在")
		return
	}
	if err := db.DeleteLineGroupChain(s.DB, chainID); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.respondGroup(w, g.ID, admin)
}

func (s *Server) apiDeleteLineGroup(w http.ResponseWriter, r *http.Request, admin bool) {
	g, _, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	if err := db.DeleteLineGroup(s.DB, g.ID); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"ok": true})
}

// --- manual controls ----------------------------------------------------------

func (s *Server) apiSwitchLineGroup(w http.ResponseWriter, r *http.Request, admin bool) {
	g, _, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	var body struct {
		ChainID int64 `json:"chain_id"`
		// Via marks a topology-drag origin; audit-only, like rule.save.
		Via string `json:"via"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	result, err := s.executeLineGroupSwitch(g.ID, body.ChainID, "manual", actorOf(r, admin))
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errSwitchRateLimited) {
			code = http.StatusTooManyRequests
		}
		jsonErr(w, code, err.Error())
		return
	}
	if body.Via == "topology-drag" {
		if u := userFromCtx(r.Context()); u != nil {
			db.WriteAudit(s.DB, u.ID, "linegroup.switch", strconv.FormatInt(g.ID, 10),
				fmt.Sprintf("切至候选 %d · via=topology-drag", body.ChainID))
		}
	}
	nodeByID, userByID, segCache, _ := s.lgContext()
	v, verr := s.buildLGView(g, nodeByID, userByID, segCache)
	if verr != nil {
		jsonOK(w, map[string]any{"result": result})
		return
	}
	jsonOK(w, map[string]any{"result": result, "group": v})
}

func (s *Server) apiAdoptLineGroup(w http.ResponseWriter, r *http.Request, admin bool) {
	g, rule, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	chains, err := db.ListLineGroupChains(s.DB, g.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	currentVias := s.currentLogicalVias(rule)
	var targetID int64
	for _, c := range chains {
		if db.ViasEqual(c.ViaNodeIDs, currentVias) {
			targetID = c.ID
		}
	}
	if targetID == 0 {
		cfg := s.autoswitchCfg()
		if len(chains) >= cfg.MaxChains {
			jsonErr(w, http.StatusBadRequest, "候选已满，无法把当前链加入候选，请先删除一条候选")
			return
		}
		id, err := db.AddLineGroupChain(s.DB, g.ID, "", currentVias, len(chains))
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		targetID = id
	}
	res, err := s.switchChain(g.ID, targetID, switchOpts{
		reason: "manual", actor: actorOf(r, admin), bypassRate: true, resolveDriftTo: targetID,
	})
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	nodeByID, userByID, segCache, _ := s.lgContext()
	if v, verr := s.buildLGView(g, nodeByID, userByID, segCache); verr == nil {
		jsonOK(w, map[string]any{"result": res, "group": v})
		return
	}
	jsonOK(w, map[string]any{"result": res})
}

func (s *Server) apiRetestLineGroup(w http.ResponseWriter, r *http.Request, admin bool) {
	g, _, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	rt := s.asw()
	now := time.Now().Unix()
	rt.mu.Lock()
	if last := rt.retestAt[g.ID]; now-last < 60 {
		rt.mu.Unlock()
		jsonErr(w, http.StatusTooManyRequests, "重测过于频繁，请 1 分钟后再试")
		return
	}
	rt.retestAt[g.ID] = now
	rt.mu.Unlock()
	if err := s.aswRetestGroup(g); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.respondGroup(w, g.ID, admin)
}

func (s *Server) apiLineGroupSwitchLog(w http.ResponseWriter, r *http.Request, admin bool) {
	g, rule, ok := s.loadGroupForActor(w, r, admin)
	if !ok {
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	entries, err := db.ListSwitchLog(s.DB, g.ID, limit)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	nodeByID, _, _, err := s.lgContext()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	chains, _ := db.ListLineGroupChains(s.DB, g.ID)
	byChain := map[int64]*db.LineGroupChain{}
	for _, c := range chains {
		byChain[c.ID] = c
	}
	label := func(chainID int64) string {
		if c := byChain[chainID]; c != nil {
			return chainLabel(rule, c.ViaNodeIDs, nodeByID)
		}
		return fmt.Sprintf("候选 #%d（已删除）", chainID)
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		fromLabel := "—"
		if e.FromChain != nil {
			fromLabel = label(*e.FromChain)
		}
		out = append(out, map[string]any{
			"id": e.ID, "at": e.At, "from_chain": e.FromChain, "to_chain": e.ToChain,
			"from_label": fromLabel, "to_label": label(e.ToChain),
			"reason": e.Reason, "actor": e.Actor, "result": e.Result, "detail": e.Detail,
		})
	}
	jsonOK(w, map[string]any{"entries": out})
}

// fillLineGroupBadges attaches the line-group badge to rule list items in
// one summaries query (no per-rule lookups).
func (s *Server) fillLineGroupBadges(items []ruleListItem) {
	if len(items) == 0 {
		return
	}
	badges, err := db.ListLineGroupBadges(s.DB)
	if err != nil || len(badges) == 0 {
		return
	}
	byRule := map[int64]*db.LineGroupBadge{}
	for _, b := range badges {
		byRule[b.RuleID] = b
	}
	for i := range items {
		if items[i].Rule == nil {
			continue
		}
		if b := byRule[items[i].Rule.ID]; b != nil {
			items[i].LineGroup = &ruleLineGroupBadge{
				ID: b.GroupID, Mode: b.Mode, ActiveGrade: b.ActiveGrade,
				CandidateCount: b.CandidateCount, Drift: b.Drift,
			}
		}
	}
}

// --- topology ---------------------------------------------------------------

// userOwnsSegment reports whether the segment is deployed by one of the
// user's own rules (the same deployed-segment set the sampler covers).
func (s *Server) userOwnsSegment(uid int64, key segRef) bool {
	rules, err := db.ListRulesByUser(s.DB, uid)
	if err != nil {
		return false
	}
	for _, r := range rules {
		if r.Disabled || r.Proto == "udp" {
			continue
		}
		hops, err := db.ListRuleHops(s.DB, r.ID)
		if err != nil || len(hops) == 0 {
			continue
		}
		hopInputs := make([]db.HopInput, 0, len(hops))
		for _, h := range hops {
			hopInputs = append(hopInputs, db.HopInput{NodeID: h.NodeID, ViaNodeID: h.ViaNodeID})
		}
		for _, k := range chainSegments(r, hopInputs) {
			if k == key {
				return true
			}
		}
	}
	return false
}

// apiSegmentHistory serves one segment's 5-minute history buckets
// (seg_quality_hist) for the topology trend view, plus sample-weighted
// avg / max over buckets that saw at least one successful sample.
// Permission mirrors apiTopology: admins may query any segment; users only
// segments deployed by their own rules, and only while user topology is
// enabled. The numbers are segment-level sampling trends, never whole-chain
// live measurements — the UI labels them as such.
func (s *Server) apiSegmentHistory(w http.ResponseWriter, r *http.Request, admin bool) {
	if !admin && !s.userTopologyEnabled() {
		jsonErr(w, http.StatusForbidden, "管理员已关闭用户网络拓扑")
		return
	}
	q := r.URL.Query()
	from, errFrom := strconv.ParseInt(q.Get("from"), 10, 64)
	to, errTo := strconv.ParseInt(q.Get("to"), 10, 64)
	target := q.Get("target")
	if errFrom != nil || errTo != nil || from <= 0 || (to == 0 && target == "") || (to != 0 && target != "") {
		jsonErr(w, http.StatusBadRequest, "段参数不正确")
		return
	}
	hours := 48
	if h, err := strconv.Atoi(q.Get("hours")); err == nil && (h == 6 || h == 48) {
		hours = h
	}
	key := segRef{From: from, To: to, Target: target}
	if !admin {
		u := userFromCtx(r.Context())
		if u == nil {
			jsonErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		if !s.userOwnsSegment(u.ID, key) {
			jsonErr(w, http.StatusForbidden, "无权查看该段")
			return
		}
	}
	now := time.Now().Unix()
	rows, err := db.ListSegQualityHist(s.DB, from, to, target, (now-int64(hours)*3600)/300)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var sumW, wAvg, maxMs float64
	var hasStats bool
	for _, b := range rows {
		if b.FailPct >= 100 || b.Samples == 0 {
			continue
		}
		hasStats = true
		wAvg += b.AvgMs * float64(b.Samples)
		sumW += float64(b.Samples)
		if b.AvgMs > maxMs {
			maxMs = b.AvgMs
		}
	}
	var avgOut, maxOut any
	if hasStats && sumW > 0 {
		avgOut = wAvg / sumW
		maxOut = maxMs
	}
	var current any
	if sq, _ := db.GetSegQuality(s.DB, from, to, target); sq != nil && sq.Samples > 0 {
		fromNode, _ := db.GetNode(s.DB, from)
		toDown := false
		if to != 0 {
			toNode, _ := db.GetNode(s.DB, to)
			toDown = s.engineNodeDown(toNode, now)
		}
		sc, known, hard := segScoreOf(sq, s.engineNodeDown(fromNode, now), toDown)
		grade := "unknown"
		if known {
			grade = gradeOf(sc)
			if hard {
				grade = "down"
			}
		}
		current = map[string]any{
			"ewma_ms": sq.EwmaMs, "baseline_ms": sq.BaselineMs,
			"fail_rate": sq.FailRate, "samples": sq.Samples,
			"last_ok_at": sq.LastOKAt, "grade": grade,
		}
	}
	jsonOK(w, map[string]any{
		"from_node_id": from, "to_node_id": to, "target": target,
		"hours": hours, "buckets": rows, "avg_ms": avgOut, "max_ms": maxOut,
		"current": current,
	})
}

type topoChainView struct {
	RuleID    int64  `json:"rule_id"`
	RuleName  string `json:"rule_name"`
	OwnerID   *int64 `json:"owner_id"`
	OwnerName string `json:"owner_name,omitempty"`
	Proto     string `json:"proto"`
	Disabled  bool   `json:"disabled"`
	EntryNode int64  `json:"entry_node_id"`
	Exit      string `json:"exit"`
	ExitHost  string `json:"exit_host"`
	ExitPort  int    `json:"exit_port"`
	// ExitCountry is the GeoIP country of the exit host ("" when unknown);
	// display-only flag data, never a routing input.
	ExitCountry string `json:"exit_country,omitempty"`
	ExitLabel   string `json:"exit_label,omitempty"`
	TodayBytes  int64  `json:"today_bytes"`
	// RecentBytes is the chain's bytes in the trailing 5-minute window
	// (entry-hop samples); the topology page's alternate line-width caliber.
	RecentBytes int64         `json:"recent_bytes"`
	LatencyMs   *float64      `json:"latency_ms"`
	Status      string        `json:"status"` // ok|degraded|down|unknown
	GroupID     *int64        `json:"group_id"`
	Hops        []topoHop     `json:"hops"`
	Segments    []segEvalView `json:"segments"`
	// ViaNodeIDs is the rule's logical middle-layer path (drag-rewire
	// operates on logical legs, not the expanded physical hops).
	ViaNodeIDs []int64 `json:"via_node_ids"`
	// Draggable reports whether the physical hop sequence is exactly the
	// logical path (entry + vias): only then does every graph segment map
	// to one logical leg and segment dragging is well-defined. Composite
	// chains (a logical node expanding to several physical hops) stay
	// form-only this phase.
	Draggable       bool `json:"draggable"`
	EntryListenPort int  `json:"entry_listen_port"`
	// OwnerGrants (admin payload only) lists the node IDs the chain's
	// owner is granted, when the owner is a regular user; nil means no
	// grant restriction (admin-owned or ownerless rule). The topology
	// drag pre-judgement mirrors the server-side grant check with it.
	OwnerGrants []int64 `json:"owner_grants"`
}

type topoHop struct {
	NodeID  int64  `json:"node_id"`
	Name    string `json:"name"`
	Online  bool   `json:"online"`
	Country string `json:"country,omitempty"`
}

func (s *Server) apiTopology(w http.ResponseWriter, r *http.Request, admin bool) {
	// Admin can hide the topology from users (user_topology_enabled=0); the
	// gate lives here, not just in the UI, so direct API calls are refused
	// too. The admin side is never gated.
	if !admin && !s.userTopologyEnabled() {
		jsonErr(w, http.StatusForbidden, "管理员已关闭用户网络拓扑")
		return
	}
	var ownerFilter *int64
	if admin {
		if raw := r.URL.Query().Get("user_id"); raw != "" {
			if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
				ownerFilter = &id
			}
		}
	} else {
		u := userFromCtx(r.Context())
		if u == nil {
			jsonErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		ownerFilter = &u.ID
	}
	nodeByID, userByID, segCache, err := s.lgContext()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Admin-only drag support data: per-user granted node sets for the
	// topology drag pre-judgement (owner_grants on each chain).
	grantsByUser := map[int64][]int64{}
	if admin {
		if grants, gerr := db.ListAllGrants(s.DB); gerr == nil {
			for _, g := range grants {
				grantsByUser[g.UserID] = append(grantsByUser[g.UserID], g.NodeID)
			}
		}
	}
	var rules []*db.Rule
	if ownerFilter != nil {
		rules, err = db.ListRulesByOwnerIDs(s.DB, []int64{*ownerFilter})
	} else {
		rules, err = db.ListAllRules(s.DB)
	}
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	groups, _ := db.ListLineGroups(s.DB)
	groupByRule := map[int64]*db.LineGroup{}
	for _, g := range groups {
		groupByRule[g.RuleID] = g
	}
	now := time.Now().Unix()
	todayByRule, _ := db.RuleTrafficToday(s.DB, now)
	// GeoIP countries are display-only; resolve once per node/host per
	// request (the resolver additionally caches across requests).
	nodeCountry := map[int64]string{}
	countryOfNode := func(id int64) string {
		if cc, ok := nodeCountry[id]; ok {
			return cc
		}
		cc := sharedGeo.countryForNode(nodeByID[id])
		nodeCountry[id] = cc
		return cc
	}
	chainsOut := make([]topoChainView, 0, len(rules))
	var totalToday int64
	summary := map[string]int{"ok": 0, "degraded": 0, "down": 0, "unknown": 0}
	for _, rule := range rules {
		tv := topoChainView{
			RuleID: rule.ID, RuleName: rule.Name, Proto: rule.Proto, Disabled: rule.Disabled,
			EntryNode: rule.NodeID, Exit: net.JoinHostPort(rule.ExitHost, strconv.Itoa(rule.ExitPort)),
			ExitHost: rule.ExitHost, ExitPort: rule.ExitPort,
			ExitCountry: sharedGeo.countryForHost(rule.ExitHost),
			RecentBytes: s.Hub.RuleRecentBytes(rule.ID),
			Status:      "unknown", Segments: []segEvalView{}, Hops: []topoHop{},
			ViaNodeIDs: append([]int64{}, rule.ViaNodeIDs...), EntryListenPort: rule.EntryListenPort,
		}
		if tv.ViaNodeIDs == nil {
			tv.ViaNodeIDs = []int64{}
		}
		if rule.OwnerID.Valid {
			oid := rule.OwnerID.Int64
			tv.OwnerID = &oid
			if u := userByID[oid]; u != nil {
				tv.OwnerName = u.Username
				// Grant restriction applies only to regular users (the
				// same caliber as the rule-edit and switch paths).
				if admin && u.Role == "user" {
					tv.OwnerGrants = append([]int64{}, grantsByUser[oid]...)
					if tv.OwnerGrants == nil {
						tv.OwnerGrants = []int64{}
					}
				}
			}
		}
		if g := groupByRule[rule.ID]; g != nil {
			tv.GroupID = &g.ID
		}
		hops, herr := db.ListRuleHops(s.DB, rule.ID)
		if herr == nil {
			// Draggable iff the expanded physical hops are exactly the
			// logical path (entry + vias) — see topoChainView.Draggable.
			logical := append([]int64{rule.NodeID}, rule.ViaNodeIDs...)
			if len(hops) == len(logical) {
				same := true
				for i, h := range hops {
					if h.NodeID != logical[i] {
						same = false
						break
					}
				}
				tv.Draggable = same
			}
			hopInputs := make([]db.HopInput, 0, len(hops))
			anyDown := false
			for _, h := range hops {
				hopInputs = append(hopInputs, db.HopInput{NodeID: h.NodeID, ViaNodeID: h.ViaNodeID})
				name := fmt.Sprintf("#%d", h.NodeID)
				online := true
				if n := nodeByID[h.NodeID]; n != nil {
					name = n.Name
					online = !s.engineNodeDown(n, now)
				}
				if !online {
					anyDown = true
				}
				tv.Hops = append(tv.Hops, topoHop{NodeID: h.NodeID, Name: name, Online: online, Country: countryOfNode(h.NodeID)})
			}
			segs := chainSegments(rule, hopInputs)
			allKnown := len(segs) > 0
			allMeasured := len(segs) > 0
			latSum := 0.0
			worst := ""
			for _, key := range segs {
				fromDown := s.engineNodeDown(nodeByID[key.From], now)
				toDown := false
				if !key.exitLeg() {
					toDown = s.engineNodeDown(nodeByID[key.To], now)
				}
				q := segCache[key]
				sc, known, hard := segScoreOf(q, fromDown, toDown)
				sv := segEvalView{From: key.From, To: key.To, Target: key.Target, Known: known, Grade: "unknown"}
				if q != nil {
					sv.EwmaMs = q.EwmaMs
					sv.FailRate = q.FailRate
					sv.Measured = q.Samples > 0 && q.LastOKAt > 0
				}
				if known {
					sv.Score = &sc
					sv.Grade = gradeOf(sc)
					if hard {
						sv.Grade = "down"
					}
					if q != nil {
						latSum += q.EwmaMs
					} else {
						allMeasured = false
					}
				} else {
					allKnown = false
					allMeasured = false
				}
				switch {
				case sv.Grade == "down":
					worst = "down"
				case sv.Grade == "congested" && worst != "down":
					worst = "degraded"
				}
				tv.Segments = append(tv.Segments, sv)
			}
			switch {
			case anyDown || worst == "down":
				tv.Status = "down"
			case worst == "degraded":
				tv.Status = "degraded"
			case allKnown:
				tv.Status = "ok"
				if allMeasured {
					lat := latSum
					tv.LatencyMs = &lat
				}
			default:
				tv.Status = "unknown"
			}
			if rule.Disabled {
				tv.Status = "unknown"
			}
		}
		tv.TodayBytes = todayByRule[rule.ID]
		totalToday += tv.TodayBytes
		summary[tv.Status]++
		chainsOut = append(chainsOut, tv)
	}

	// Group bundles for the topology page's group cards/drawers.
	groupViews := []lgView{}
	for _, g := range groups {
		if ownerFilter != nil {
			gr, err := db.GetRule(s.DB, g.RuleID)
			if err != nil || gr == nil || !gr.OwnerID.Valid || gr.OwnerID.Int64 != *ownerFilter {
				continue
			}
		}
		v, err := s.buildLGView(g, nodeByID, userByID, segCache)
		if err == nil {
			groupViews = append(groupViews, *v)
		}
	}
	// The node list doubles as the candidate picker source. Admins see the
	// whole panel; users only see nodes their own chains reference, so the
	// portal never enumerates other customers' infrastructure.
	referenced := map[int64]bool{}
	if !admin {
		for _, tv := range chainsOut {
			referenced[tv.EntryNode] = true
			for _, h := range tv.Hops {
				referenced[h.NodeID] = true
			}
		}
		for _, gv := range groupViews {
			for _, c := range gv.Chains {
				for _, v := range c.ViaNodeIDs {
					referenced[v] = true
				}
			}
		}
	}
	nodeViews := make([]map[string]any, 0, len(nodeByID))
	for _, n := range nodeByID {
		if !admin && !referenced[n.ID] {
			continue
		}
		nv := map[string]any{
			"id": n.ID, "name": n.Name, "online": !s.engineNodeDown(n, now),
			"disabled": n.Disabled, "node_type": n.NodeType,
			"country": countryOfNode(n.ID),
		}
		if admin {
			// Drag pre-judgement needs node roles (via-bit check).
			nv["roles"] = n.Roles
		}
		nodeViews = append(nodeViews, nv)
	}
	resp := map[string]any{
		"nodes":  nodeViews,
		"chains": chainsOut,
		"groups": groupViews,
		"summary": map[string]any{
			"rules": len(chainsOut), "today_bytes": totalToday,
			"ok": summary["ok"], "degraded": summary["degraded"],
			"down": summary["down"], "unknown": summary["unknown"],
		},
		"autoswitch_enabled": s.autoswitchCfg().Enabled,
	}
	if admin {
		// Binding edges (node-pair level) for the drag legality
		// pre-judgement; the server-side checks stay authoritative.
		edges, berr := db.ListAllNodeBindings(s.DB)
		if berr == nil {
			bl := make([]map[string]any, 0, len(edges))
			for _, e := range edges {
				bl = append(bl, map[string]any{"from": e.UpstreamNodeID, "to": e.DownstreamNodeID})
			}
			resp["bindings"] = bl
		}
	}
	jsonOK(w, resp)
}
