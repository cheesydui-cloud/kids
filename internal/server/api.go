package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"

	"nft/internal/cloudflare"
	"nft/internal/db"
	"nft/internal/landing"
	"nft/internal/netguard"
	"nft/internal/resolver"
)

// --- JSON helpers ---

func jsonOK(w http.ResponseWriter, data any) {
	if m, ok := data.(map[string]any); ok {
		ensureNonNilSlices(m)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	// Audit E8: every JSON API body goes through here; cap it like
	// the upload endpoints already do.
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
	return json.NewDecoder(r.Body).Decode(v)
}

// jsonRegenerateErr reports a RegenerateRule error over HTTP. A duplicate
// physical node in the resolved chain is a conflict between the entry/via
// selections the caller picked, not a malformed request, so it maps to 409;
// every other RegenerateRule failure (bad relay host, exhausted ports, ...)
// stays 400.
func jsonRegenerateErr(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, db.ErrDuplicateChainNode) {
		code = http.StatusConflict
	}
	jsonErr(w, code, err.Error())
}

// ensureNonNilSlices replaces nil slices with empty slices so JSON
// serialization produces [] instead of null.
func ensureNonNilSlices(m map[string]any) {
	for k, v := range m {
		if v == nil {
			continue
		}
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			m[k] = []any{}
		}
	}
}

// normalizeAgentVersion replaces the vague "latest" alias with the concrete
// server version when the binary SHA proves the agent is actually current.
// This keeps the panel display consistent even when an older installer wrote
// "latest" into /etc/nft/agent.version.
func normalizeAgentVersion(n *db.Node, latestVersion, latestSHA string) {
	if n == nil || n.AgentVersion != "latest" {
		return
	}
	if n.AgentSHA != "" && latestSHA != "" && n.AgentSHA == latestSHA {
		n.AgentVersion = latestVersion
	}
}

// --- API auth middleware ---

func (s *Server) requireAPIAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil || c.Value == "" {
			jsonErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		u, err := db.GetSessionUser(s.DB, c.Value)
		if err != nil || u == nil {
			http.SetCookie(w, newSessionCookie(r, "", -1))
			jsonErr(w, http.StatusUnauthorized, "会话已过期")
			return
		}
		if u.Disabled {
			jsonErr(w, http.StatusForbidden, "账号已被禁用")
			return
		}
		ctx := r.Context()
		ctx = withUser(ctx, u)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) requireTokenAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimPrefix(auth, "Bearer ")
		}
		if token == "" {
			token = r.URL.Query().Get("token")
		}
		if token == "" {
			jsonErr(w, http.StatusUnauthorized, "缺少 API Token")
			return
		}
		u, t, err := db.GetUserByAPIToken(s.DB, token)
		if err != nil {
			jsonErr(w, http.StatusUnauthorized, "无效的 API Token")
			return
		}
		if t.Disabled {
			jsonErr(w, http.StatusForbidden, "Token 已停用")
			return
		}
		if u.Disabled {
			jsonErr(w, http.StatusForbidden, "账号已被禁用")
			return
		}
		db.TouchAPITokenUsage(s.DB, t.ID)
		ctx := withUser(r.Context(), u)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// --- Dispatcher helpers for JSON handlers (no flash cookies) ---

func (s *Server) apiDispatch(nodeID int64) error {
	if s.Dispatcher == nil {
		return nil
	}
	return s.dispatchToNode(nodeID)
}

func (s *Server) apiDispatchFanout(nodeIDs []int64) {
	for _, n := range nodeIDs {
		if err := s.dispatchToNode(n); err != nil {
			log.Printf("api dispatch node %d: %v", n, err)
		}
	}
}

// --- Auth endpoints ---

func (s *Server) apiLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	limitKey := clientIP(r) + "\x00" + body.Username
	if s.loginLimiter != nil && !s.loginLimiter.allowed(limitKey) {
		jsonErr(w, http.StatusTooManyRequests, "登录尝试过于频繁，请稍后再试")
		return
	}
	u, err := db.GetUserByUsername(s.DB, body.Username)
	if err != nil {
		// Run a comparison against a dummy hash so the response time matches
		// the "user exists but wrong password" path, defeating username
		// enumeration via timing.
		_ = bcrypt.CompareHashAndPassword(dummyPwHash, []byte(body.Password))
		if s.loginLimiter != nil {
			s.loginLimiter.recordFailure(limitKey)
		}
		jsonErr(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PwHash), []byte(body.Password)) != nil {
		if s.loginLimiter != nil {
			s.loginLimiter.recordFailure(limitKey)
		}
		jsonErr(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	if u.Disabled {
		jsonErr(w, http.StatusForbidden, "账号已被禁用")
		return
	}
	if s.loginLimiter != nil {
		s.loginLimiter.recordSuccess(limitKey)
	}
	token, err := db.CreateSession(s.DB, u.ID, sessionTTL)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "登录失败")
		return
	}
	http.SetCookie(w, newSessionCookie(r, token, int(sessionTTL.Seconds())))
	db.WriteAudit(s.DB, u.ID, "login", "", "")
	// Include panel_name/version so the SPA can brand the sidebar immediately
	// after login without waiting for a second /me round-trip (which used to
	// leave the brand stuck on the "nft" fallback until a full page refresh).
	brand := s.brandingPayload()
	out := map[string]any{
		"user":       apiUserView(u),
		"panel_name": brand["panel_name"],
		"logo_url":   brand["logo_url"],
		"version":    serverVersion(),
		"panel_skin": s.panelSkin(),
	}
	if u.Role == "admin" {
		out["monitor_url"] = s.monitorURL()
	}
	jsonOK(w, out)
}

func (s *Server) apiLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = db.DeleteSession(s.DB, c.Value)
	}
	http.SetCookie(w, newSessionCookie(r, "", -1))
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiMe(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	brand := s.brandingPayload()
	panelName, _ := brand["panel_name"].(string)
	userView := apiUserSelfView(u)
	// Older clients still read has_landing_source. Fold in present landing
	// exits, including node-pool imports with source='repo'. The panel no
	// longer uses this flag for navigation.
	if !userView["has_landing_source"].(bool) {
		if exits, _ := db.PresentLandingExitsForUser(s.DB, u.ID); len(exits) > 0 {
			userView["has_landing_source"] = true
		}
	}
	out := map[string]any{"user": userView, "panel_name": panelName, "logo_url": brand["logo_url"], "version": serverVersion(), "panel_skin": s.panelSkin()}
	if u.Role == "admin" {
		out["monitor_url"] = s.monitorURL()
	}
	jsonOK(w, out)
}

func (s *Server) apiChangePassword(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PwHash), []byte(body.OldPassword)) != nil {
		jsonErr(w, http.StatusBadRequest, "原密码不正确")
		return
	}
	if len(body.NewPassword) < 6 {
		jsonErr(w, http.StatusBadRequest, "新密码至少 6 位")
		return
	}
	if body.NewPassword == body.OldPassword {
		jsonErr(w, http.StatusBadRequest, "新密码与原密码相同")
		return
	}
	hash, err := HashPassword(body.NewPassword)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "哈希失败")
		return
	}
	if _, err := s.DB.Exec(`UPDATE users SET pw_hash=? WHERE id=?`, hash, u.ID); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cur, _ := r.Cookie(sessionCookie)
	if cur != nil {
		_, _ = s.DB.Exec(`DELETE FROM sessions WHERE user_id=? AND token<>?`, u.ID, db.HashToken(cur.Value))
	}
	db.WriteAudit(s.DB, u.ID, "user.change_password", "", "")
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiChangeUsername(w http.ResponseWriter, r *http.Request) {
	// Self-service username change is disabled: usernames are assigned by admin.
	// Keep the route so old clients get a clear error instead of 404.
	jsonErr(w, http.StatusForbidden, "用户名不可自行修改，请联系管理员")
}

// --- Dashboard ---

const dashboardCacheTTL = 5 * time.Second

func (s *Server) apiDashboard(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	s.dashMu.Lock()
	if s.dashBody != nil && now.Before(s.dashUntil) {
		body := s.dashBody
		s.dashMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		return
	}
	s.dashMu.Unlock()

	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点统计失败: "+err.Error())
		return
	}
	s.reconcileNodeOnline(nodes)
	db.ResolveCompositeAll(s.DB, nodes)
	nodeTraffic, err := db.NodeTrafficSums(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点流量失败: "+err.Error())
		return
	}
	// The dashboard only shows aggregates over rules/users, so compute them
	// server-side instead of shipping the full rules and users arrays (plus a
	// node_by_id map the UI never read) on every load.
	ruleCount, err := db.CountAllRules(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则统计失败: "+err.Error())
		return
	}
	ruleCountByNode, err := db.RuleCountByNode(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则分布失败: "+err.Error())
		return
	}
	totalBytes, err := db.TotalBillableUserTrafficBytes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取流量统计失败: "+err.Error())
		return
	}
	// today/month/hourly are last-hop actual usage (no rate). The curve reads
	// traffic, not per-node totals: those stack every hop on a path.
	todayRawBytes, err := db.TodayUserRawTrafficBytes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取今日流量失败: "+err.Error())
		return
	}
	monthRawBytes, err := db.MonthUserRawTrafficBytes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取本月流量失败: "+err.Error())
		return
	}
	hourly, err := db.Last24hRawTraffic(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取小时流量失败: "+err.Error())
		return
	}
	if hourly == nil {
		hourly = []db.HourlyTrafficPoint{}
	}
	userCount, err := db.CountUsers(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取用户统计失败: "+err.Error())
		return
	}
	// Landing exits due within 7 days (and already expired present rows) for
	// the admin expiry calendar on the ops overview.
	landingSoon, err := db.ListLandingExitsExpiringWithin(s.DB, 7*24*3600)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取到期提醒失败: "+err.Error())
		return
	}
	if landingSoon == nil {
		landingSoon = []db.LandingExitSoonItem{}
	}
	art, _ := s.loadAgentArtifact()
	latestAgentSHA := ""
	if art != nil {
		latestAgentSHA = art.SHA
	}
	latestAgentVersion := serverVersion()
	for _, n := range nodes {
		normalizeAgentVersion(n, latestAgentVersion, latestAgentSHA)
	}
	payload := map[string]any{
		"nodes":                s.adminViews(nodes, latestAgentVersion, latestAgentSHA, now),
		"node_traffic":         nodeTraffic,
		"rule_count":           ruleCount,
		"rule_count_by_node":   ruleCountByNode,
		"total_bytes":          totalBytes,
		"today_raw_bytes":      todayRawBytes,
		"month_raw_bytes":      monthRawBytes,
		"hourly_raw":           hourly,
		"user_count":           userCount,
		"landing_expiring":     landingSoon,
		"latest_agent_version": latestAgentVersion,
		"latest_agent_sha":     latestAgentSHA,
		"panel_lease_hours":    panelLeaseHoursFromDB(s.DB),
	}
	ensureNonNilSlices(payload)
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		jsonErr(w, http.StatusInternalServerError, "编码仪表盘失败: "+err.Error())
		return
	}
	body := append([]byte(nil), buf.Bytes()...)
	s.dashMu.Lock()
	s.dashBody = body
	s.dashUntil = time.Now().Add(dashboardCacheTTL)
	s.dashMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// --- Nodes ---

func (s *Server) apiListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.reconcileNodeOnline(nodes)
	db.ResolveCompositeAll(s.DB, nodes)
	panelURL, _ := db.GetSetting(s.DB, "panel_url")
	panelName, _ := db.GetSetting(s.DB, "panel_name")
	showRate, _ := db.GetSetting(s.DB, "show_rate_to_user")
	nodeTraffic, err := db.NodeTrafficSums(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点流量失败: "+err.Error())
		return
	}
	nodeRawTraffic, err := db.NodeRawTraffic(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点原始流量失败: "+err.Error())
		return
	}
	if nodeTraffic == nil {
		nodeTraffic = map[int64]int64{}
	}
	if nodeRawTraffic == nil {
		nodeRawTraffic = map[int64]int64{}
	}
	art, _ := s.loadAgentArtifact()
	latestAgentSHA := ""
	if art != nil {
		latestAgentSHA = art.SHA
	}
	lv := serverVersion()
	for _, n := range nodes {
		normalizeAgentVersion(n, lv, latestAgentSHA)
	}
	views := s.adminViews(nodes, lv, latestAgentSHA, time.Now())
	jsonOK(w, map[string]any{
		"nodes": views, "panel_url": panelURL, "panel_name": panelName,
		"node_traffic":         nodeTraffic,
		"node_raw_traffic":     nodeRawTraffic,
		"latest_agent_version": lv,
		"latest_agent_sha":     latestAgentSHA,
		"show_rate_to_user":    showRate == "1",
		"panel_lease_hours":    panelLeaseHoursFromDB(s.DB),
	})
}

// defaultGrantMaxForwards is the per-node forward cap applied when a grant is
// created without an explicit value.
const defaultGrantMaxForwards = 10

// grantInitialUsers grants the given users access to a freshly created node.
// It deliberately accepts DBTX so node creation can make the node, composite
// hops, and grants one atomic database change.
func (s *Server) grantInitialUsers(d db.DBTX, nodeID int64, userIDs []int64) error {
	for _, uid := range userIDs {
		if err := db.GrantNode(d, uid, nodeID, defaultGrantMaxForwards, 0); err != nil {
			return fmt.Errorf("授权用户 %d 失败: %w", uid, err)
		}
	}
	return nil
}

func (s *Server) apiCreateNode(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		Name           string  `json:"name"`
		Secret         string  `json:"secret"`
		NodeType       string  `json:"node_type"`
		PortRange      string  `json:"port_range"`
		RateMultiplier float64 `json:"rate_multiplier"`
		Unidirectional bool    `json:"unidirectional"`
		UserIDs        []int64 `json:"user_ids"`
		Hops           []struct {
			NodeID int64  `json:"node_id"`
			Mode   string `json:"mode"`
			// TrafficMultiplier is deprecated and ignored: a composite's
			// billing multiplier is its own rate_multiplier column now
			// (set via the top-level RateMultiplier field), not a per-hop
			// sum. The field stays so older clients still get a valid
			// decode.
			TrafficMultiplier *float64 `json:"traffic_multiplier"`
		} `json:"hops"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" {
		jsonErr(w, http.StatusBadRequest, "name 不能为空")
		return
	}

	nodeType := strings.TrimSpace(body.NodeType)
	if nodeType != "" && nodeType != "composite" {
		jsonErr(w, http.StatusBadRequest, "node_type 必须为空或 composite")
		return
	}
	if nodeType == "composite" {
		// Create a composite node with hops
		if len(body.Hops) < 2 {
			jsonErr(w, http.StatusBadRequest, "组合节点至少需要 2 个子节点")
			return
		}
		childIDs := make([]int64, len(body.Hops))
		for i, h := range body.Hops {
			childIDs[i] = h.NodeID
		}
		if err := s.validateCompositeChildren(childIDs); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if body.RateMultiplier < 0 {
			jsonErr(w, http.StatusBadRequest, "rate_multiplier 不能为负数")
			return
		}
		tx, err := s.DB.Begin()
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer tx.Rollback()
		n, err := db.CreateNode(tx, body.Name, "", "")
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Set node_type to composite
		if _, err := tx.Exec(`UPDATE nodes SET node_type='composite' WHERE id=?`, n.ID); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		nodeHops := make([]db.NodeHop, len(body.Hops))
		for i, h := range body.Hops {
			mode := strings.ToLower(strings.TrimSpace(h.Mode))
			if mode == "" {
				mode = "userspace"
			}
			if mode != "kernel" && mode != "userspace" {
				jsonErr(w, http.StatusBadRequest, "转发模式必须为 kernel 或 userspace")
				return
			}
			nodeHops[i] = db.NodeHop{NodeID: n.ID, Position: i, HopNodeID: h.NodeID, Mode: mode, TrafficMultiplier: 0}
		}
		if err := db.CreateNodeHops(tx, n.ID, nodeHops); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Create can't distinguish an unset multiplier from an explicit 0: an
		// absent JSON field decodes to 0 too. So 0 keeps the default 1.0 here;
		// configuring a node as free (0) is done afterward via the dedicated
		// rate-multiplier endpoint, which alone treats 0 as the free marker.
		if err := s.grantInitialUsers(tx, n.ID, body.UserIDs); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := tx.Commit(); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		n, err = db.GetNode(s.DB, n.ID)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "node.create_composite", strconv.FormatInt(n.ID, 10), body.Name)
		for _, uid := range body.UserIDs {
			db.WriteAudit(s.DB, u.ID, "user.grant_node", strconv.FormatInt(uid, 10), strconv.FormatInt(n.ID, 10))
		}
		// Composite nodes have no agent credential, so no secret to reveal.
		jsonOK(w, map[string]any{"node": n})
		return
	}

	// Default: create a remote node
	if body.PortRange != "" {
		if err := db.ValidatePortRange(strings.TrimSpace(body.PortRange)); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if body.RateMultiplier < 0 {
		jsonErr(w, http.StatusBadRequest, "rate_multiplier 不能为负数")
		return
	}
	tx, err := s.DB.Begin()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()
	n, plaintextSecret, err := db.CreateNodeWithSecret(tx, body.Name, "", strings.TrimSpace(body.Secret))
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Absent field and explicit 0 are indistinguishable on create, so 0 keeps
	// the default 1.0; free (0) is set later via the dedicated endpoint.
	if body.PortRange != "" {
		if err := db.UpdateNodePortRange(tx, n.ID, strings.TrimSpace(body.PortRange)); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := s.grantInitialUsers(tx, n.ID, body.UserIDs); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.RateMultiplier > 0 || body.PortRange != "" || body.Unidirectional {
		n, err = db.GetNode(s.DB, n.ID)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	db.WriteAudit(s.DB, u.ID, "node.create", strconv.FormatInt(n.ID, 10), body.Name)
	for _, uid := range body.UserIDs {
		db.WriteAudit(s.DB, u.ID, "user.grant_node", strconv.FormatInt(uid, 10), strconv.FormatInt(n.ID, 10))
	}
	_ = s.apiDispatch(n.ID)
	// Return the plaintext secret so the operator can copy the install command.
	jsonOK(w, map[string]any{"node": nodeAdminView(n), "secret": plaintextSecret})
}

// nodeWithSecret is the admin node-detail response shape. Since
// v0.25.16 node secrets are stored only as SHA-256 hashes (audit B1),
// the plaintext can never be read back: Secret is always empty and
// SecretHashed tells the UI to prompt a token reset (which reveals the
// fresh value once, in the reset response) instead of showing a token.
// db.Node.Secret is json:"-" so the stored hash never leaks either.
type nodeWithSecret struct {
	adminNodeView
	Secret       string `json:"secret"`
	SecretHashed bool   `json:"secret_hashed"`
}

func (s *Server) apiGetNode(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	n, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	s.reconcileNodeOnline([]*db.Node{n})
	if n.NodeType == "composite" {
		// Composite online is derived from children — load siblings for resolve.
		if all, err := db.ListNodes(s.DB); err == nil {
			s.reconcileNodeOnline(all)
			db.ResolveCompositeOnline(s.DB, all)
			for _, x := range all {
				if x.ID == n.ID {
					n.Online = x.Online
					break
				}
			}
		}
	}
	ruleHops, _ := db.ListRuleHopsByNode(s.DB, n.ID)
	if n.NodeType == "composite" {
		compositeHops, _ := db.ListRuleHopsByCompositeNode(s.DB, n.ID)
		ruleHops = append(ruleHops, compositeHops...)
	}
	panelURL, _ := db.GetSetting(s.DB, "panel_url")

	type ruleHopView struct {
		*db.RuleHop
		TotalHops  int    `json:"total_hops"`
		NodeType   string `json:"node_type"`
		RuleNodeID int64  `json:"rule_node_id"`
		OwnerID    int64  `json:"owner_id,omitempty"`
		OwnerName  string `json:"owner_name,omitempty"`
	}
	views := make([]ruleHopView, len(ruleHops))
	type ruleMeta struct {
		hopCount  int
		nodeType  string
		nodeID    int64
		ownerID   int64
		ownerName string
	}
	metaCache := make(map[int64]*ruleMeta)
	for _, rh := range ruleHops {
		if _, ok := metaCache[rh.RuleID]; !ok {
			m := &ruleMeta{}
			s.DB.QueryRow(`SELECT COUNT(*) FROM rule_hops WHERE rule_id=?`, rh.RuleID).Scan(&m.hopCount)
			s.DB.QueryRow(`SELECT COALESCE(n.node_type,'single'), r.node_id FROM rules r JOIN nodes n ON n.id=r.node_id WHERE r.id=?`, rh.RuleID).Scan(&m.nodeType, &m.nodeID)
			var ownerID sql.NullInt64
			s.DB.QueryRow(`SELECT owner_id FROM rules WHERE id=?`, rh.RuleID).Scan(&ownerID)
			if ownerID.Valid {
				m.ownerID = ownerID.Int64
				if u, e := db.GetUserByID(s.DB, ownerID.Int64); e == nil {
					m.ownerName = u.Username
				}
			}
			metaCache[rh.RuleID] = m
		}
	}
	for i, rh := range ruleHops {
		m := metaCache[rh.RuleID]
		views[i] = ruleHopView{RuleHop: rh, TotalHops: m.hopCount, NodeType: m.nodeType, RuleNodeID: m.nodeID, OwnerID: m.ownerID, OwnerName: m.ownerName}
	}

	grantedUsers, _ := db.ListUsersForNode(s.DB, n.ID)
	art, _ := s.loadAgentArtifact()
	latestAgentSHA := ""
	if art != nil {
		latestAgentSHA = art.SHA
	}
	lv := serverVersion()
	normalizeAgentVersion(n, lv, latestAgentSHA)
	// Node secrets are hash-only at rest (audit B1): the detail view
	// never carries the plaintext (it is unrecoverable by design). The
	// UI prompts a reset when the operator needs the install command.
	detailView := nodeAdminView(n)
	s.fillPackUsage(&detailView, n, time.Now())
	resp := map[string]any{
		"node": nodeWithSecret{adminNodeView: detailView, Secret: "", SecretHashed: true}, "rule_hops": views, "panel_url": panelURL,
		"panel_url_configured": panelURL != "",
		"latest_agent_version": lv,
		"latest_agent_sha":     latestAgentSHA,
		"upgrade":              deriveUpgradeStatus(n, lv, latestAgentSHA, time.Now()),
		"granted_users":        grantedUsers,
		"panel_lease_hours":    panelLeaseHoursFromDB(s.DB),
		"ip_info":              s.nodeIPInfo(n),
	}

	// Include node_hops if composite, enriched with each child's name.
	if n.NodeType == "composite" {
		nodeHops, _ := db.ListNodeHops(s.DB, n.ID)
		all, _ := db.ListNodes(s.DB)
		byID := buildMap(all, func(nd *db.Node) int64 { return nd.ID })
		views := make([]nodeHopView, len(nodeHops))
		for i, h := range nodeHops {
			nm := ""
			if nd := byID[h.HopNodeID]; nd != nil {
				nm = nd.Name
			}
			views[i] = nodeHopView{NodeHop: h, NodeName: nm}
		}
		resp["node_hops"] = views
		singleNodes := make([]*db.Node, 0)
		for _, nd := range all {
			if nd.NodeType != "composite" {
				singleNodes = append(singleNodes, nd)
			}
		}
		resp["single_nodes"] = singleNodes
		// Online is aggregated from children; reuse the same node list.
		db.ResolveCompositeAll(s.DB, all)
		for _, c := range all {
			if c.ID == n.ID {
				n.Online = c.Online
				n.EntryRelayHost = c.EntryRelayHost
				n.EntryRelayHostV6 = c.EntryRelayHostV6
				n.ExitRelayHostV6 = c.ExitRelayHostV6
				break
			}
		}
	}

	jsonOK(w, resp)
}

func (s *Server) apiListNodeHops(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	nodeHops, err := db.ListNodeHops(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"node_hops": nodeHops})
}

// apiUpdateNodeHops replaces a composite node's hop chain (membership, order
// and per-hop mode). The config modes shape rules subsequently created on the
// composite, and only for the inter-node segments: the exit segment's mode
// belongs to the rule (see hopsForChain), so the stored last-hop mode stays
// dormant until a reorder turns that hop into an inter-node one. Existing
// rules keep the modes captured when they were expanded. The multiplier is no
// longer a per-hop attribute — a composite's billing multiplier is its own
// rate_multiplier column, so hop rows carry a dormant 0 here.
func (s *Server) apiUpdateNodeHops(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.NodeType != "composite" {
		jsonErr(w, http.StatusBadRequest, "非组合节点")
		return
	}
	type hopUpdate struct {
		NodeID int64  `json:"node_id"`
		Mode   string `json:"mode"`
		// TrafficMultiplier is deprecated and ignored: a composite's billing
		// multiplier is its own rate_multiplier column now, not a per-hop
		// sum. The field stays so older clients still get a valid decode.
		TrafficMultiplier float64 `json:"traffic_multiplier"`
	}
	var body struct {
		Hops []hopUpdate `json:"hops"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if len(body.Hops) < 2 {
		jsonErr(w, http.StatusBadRequest, "组合节点至少需要 2 个子节点")
		return
	}
	childIDs := make([]int64, len(body.Hops))
	for i, hu := range body.Hops {
		if hu.NodeID == 0 {
			jsonErr(w, http.StatusBadRequest, "子节点 ID 不能为空")
			return
		}
		childIDs[i] = hu.NodeID
	}
	if err := s.validateCompositeChildren(childIDs); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	hops := make([]db.NodeHop, len(body.Hops))
	for i, hu := range body.Hops {
		mode := strings.ToLower(strings.TrimSpace(hu.Mode))
		if mode == "" {
			mode = "userspace"
		}
		if mode != "kernel" && mode != "userspace" {
			jsonErr(w, http.StatusBadRequest, "转发模式必须为 kernel 或 userspace")
			return
		}
		hops[i] = db.NodeHop{NodeID: id, Position: i, HopNodeID: hu.NodeID, Mode: mode, TrafficMultiplier: 0}
	}
	tx, err := s.DB.Begin()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()
	if err := db.DeleteNodeHops(tx, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := db.CreateNodeHops(tx, id, hops); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.update_hops", strconv.FormatInt(id, 10), node.Name)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiUpdateNodeRolesMask(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		Roles int64 `json:"roles"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Roles&^(db.NodeRoleEntry|db.NodeRoleVia) != 0 || body.Roles == 0 {
		jsonErr(w, http.StatusBadRequest, "roles invalid")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "node not found")
		return
	}
	if err := db.UpdateNodeRoles(s.DB, id, body.Roles); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.roles", strconv.FormatInt(id, 10), strconv.FormatInt(body.Roles, 10))
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiListNodeBindings(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	bs, err := db.ListBindingsForDownstream(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"bindings": bs})
}

func (s *Server) apiListAllNodeBindings(w http.ResponseWriter, r *http.Request) {
	bs, err := db.ListAllNodeBindings(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"bindings": bs})
}

func (s *Server) apiUpdateNodeBindings(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "node not found")
		return
	}
	if node.Roles&db.NodeRoleVia == 0 {
		jsonErr(w, http.StatusBadRequest, "node is not a middle layer; enable the middle layer role first")
		return
	}
	var body struct {
		Bindings []struct {
			UpstreamNodeID int64  `json:"upstream_node_id"`
			Mode           string `json:"mode"`
		} `json:"bindings"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid request format")
		return
	}
	bs := make([]db.NodeBinding, len(body.Bindings))
	seenUpstream := make(map[int64]bool, len(body.Bindings))
	for i, b := range body.Bindings {
		if b.UpstreamNodeID == id {
			jsonErr(w, http.StatusBadRequest, "cannot bind to self")
			return
		}
		if seenUpstream[b.UpstreamNodeID] {
			jsonErr(w, http.StatusBadRequest, "上游节点重复")
			return
		}
		seenUpstream[b.UpstreamNodeID] = true
		if _, err := db.GetNode(s.DB, b.UpstreamNodeID); err != nil {
			jsonErr(w, http.StatusBadRequest, "upstream node not found")
			return
		}
		// The schema and the design for junction segments both default a
		// binding edge to userspace; only NormalizeForwardMode's caller-wide
		// fallback is kernel, which would silently override that default for
		// a row that omitted mode.
		mode := strings.ToLower(strings.TrimSpace(b.Mode))
		if mode == "" {
			mode = "userspace"
		}
		if mode != "kernel" && mode != "userspace" {
			jsonErr(w, http.StatusBadRequest, "转发模式必须为 kernel 或 userspace")
			return
		}
		bs[i] = db.NodeBinding{UpstreamNodeID: b.UpstreamNodeID, DownstreamNodeID: id, Mode: mode}
	}
	if err := db.ReplaceBindingsForDownstream(s.DB, id, bs); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.bindings", strconv.FormatInt(id, 10), fmt.Sprintf("%d edges", len(bs)))
	jsonOK(w, map[string]any{"ok": true})
}

// apiListNodeDownstreamBindings lists the edges where this node is the upstream
// (the nodes cascading in behind it). Admin only.
func (s *Server) apiListNodeDownstreamBindings(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	bs, err := db.ListBindingsForUpstream(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"bindings": bs})
}

// apiUpdateNodeDownstreamBindings replaces the whole set of edges where this
// node is the upstream. The node must be able to act as an upstream (entry or
// via), and every named downstream must carry the via role so it can sit behind
// this one as a middle layer. Admin only.
func (s *Server) apiUpdateNodeDownstreamBindings(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "node not found")
		return
	}
	if node.Roles&(db.NodeRoleEntry|db.NodeRoleVia) == 0 {
		jsonErr(w, http.StatusBadRequest, "node cannot host downstreams; enable the entry or middle layer role first")
		return
	}
	var body struct {
		Bindings []struct {
			DownstreamNodeID int64  `json:"downstream_node_id"`
			Mode             string `json:"mode"`
		} `json:"bindings"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid request format")
		return
	}
	bs := make([]db.NodeBinding, len(body.Bindings))
	seen := make(map[int64]bool, len(body.Bindings))
	for i, b := range body.Bindings {
		if b.DownstreamNodeID == id {
			jsonErr(w, http.StatusBadRequest, "cannot bind to self")
			return
		}
		if seen[b.DownstreamNodeID] {
			jsonErr(w, http.StatusBadRequest, "下游节点重复")
			return
		}
		seen[b.DownstreamNodeID] = true
		down, err := db.GetNode(s.DB, b.DownstreamNodeID)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, "downstream node not found")
			return
		}
		if down.Roles&db.NodeRoleVia == 0 {
			jsonErr(w, http.StatusBadRequest, "下游节点需先开启中间层角色")
			return
		}
		// Match the downstream-side default: an omitted mode is userspace, not
		// NormalizeForwardMode's kernel fallback.
		mode := strings.ToLower(strings.TrimSpace(b.Mode))
		if mode == "" {
			mode = "userspace"
		}
		if mode != "kernel" && mode != "userspace" {
			jsonErr(w, http.StatusBadRequest, "转发模式必须为 kernel 或 userspace")
			return
		}
		bs[i] = db.NodeBinding{UpstreamNodeID: id, DownstreamNodeID: b.DownstreamNodeID, Mode: mode}
	}
	if err := db.ReplaceBindingsForUpstream(s.DB, id, bs); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.downstream_bindings", strconv.FormatInt(id, 10), fmt.Sprintf("%d edges", len(bs)))
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiRenameNode(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" {
		jsonErr(w, http.StatusBadRequest, "名称不能为空")
		return
	}
	if err := db.RenameNode(s.DB, id, body.Name); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.rename", strconv.FormatInt(id, 10), body.Name)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiSetNodeRelayHost(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.RelayHostDeclared {
		jsonErr(w, http.StatusConflict, "该字段由节点 daemon 的 --relay-host 参数管理，如需修改请更新节点配置后重启 daemon")
		return
	}
	var body struct {
		RelayHost string `json:"relay_host"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	host := strings.TrimSpace(body.RelayHost)
	if host != "" && !isValidRelayHost(host) {
		jsonErr(w, http.StatusBadRequest, "对外地址须为 IPv4 或域名，IPv6 请使用 IPv6 对外地址字段")
		return
	}
	if err := db.UpdateNodeRelayHost(s.DB, id, host); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.set_relay_host", strconv.FormatInt(id, 10), host)
	ruleIDs, _ := db.RulesReferencingNode(s.DB, id)
	if len(ruleIDs) > 0 {
		s.apiRewireRules(ruleIDs)
	}
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiSetNodeRelayHostV6(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.RelayHostV6Declared {
		jsonErr(w, http.StatusConflict, "该字段由节点 daemon 的 --relay-host-v6 参数管理，如需修改请更新节点配置后重启 daemon")
		return
	}
	var body struct {
		RelayHostV6 string `json:"relay_host_v6"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	host := strings.TrimSpace(body.RelayHostV6)
	if host != "" && !isValidRelayHostV6(host) {
		jsonErr(w, http.StatusBadRequest, "IPv6 对外地址须为有效的 IPv6 地址")
		return
	}
	// Clearing the v6 relay would brick rules whose entry family needs it:
	// RegenerateRule hard-fails them on every subsequent edit/rewire, so the
	// owner couldn't even save an unrelated rename until flipping the entry
	// type. Refuse the clear while such rules exist.
	if host == "" {
		if cnt, err := db.CountV6EntryRulesOnNode(s.DB, id); err == nil && cnt > 0 {
			jsonErr(w, http.StatusConflict, fmt.Sprintf("该节点上有 %d 条使用 v6 入口的规则，需先将它们的入口类型改为 v4 才能清除 IPv6 对外地址", cnt))
			return
		}
	}
	if err := db.UpdateNodeRelayHostV6(s.DB, id, host); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.set_relay_host_v6", strconv.FormatInt(id, 10), host)
	jsonOK(w, map[string]any{"ok": true})
}

// validateNodeCF checks CF fields against the node's relay_host (stable domain).
func validateNodeCF(relayHost string, cf db.NodeCFFields) error {
	if !cf.CFSync {
		if cf.BackendIP != "" && !cloudflare.IsIPv4(cf.BackendIP) {
			return errBad("当前 IP 必须是 IPv4 地址")
		}
		return nil
	}
	host := strings.TrimSpace(relayHost)
	if host == "" {
		return errBad("开启 CF 同步时，请先把对外地址设为域名")
	}
	if net.ParseIP(host) != nil {
		return errBad("开启 CF 同步时，对外地址须为域名（不能是 IP）")
	}
	if !resolver.PlausibleHostname(host) {
		return errBad("开启 CF 同步时，对外地址须为合法域名")
	}
	if !cloudflare.IsIPv4(cf.BackendIP) {
		return errBad("开启 CF 同步时，须填写当前 IPv4")
	}
	return nil
}

// maybeSyncNodeCF pushes an A record when the line node has cf_sync enabled.
// relay_host is the DNS name; backend_ip is the A value. Failures are stored
// on the node row so the admin can fix token/IP and retry without re-saving
// the whole form.
func (s *Server) maybeSyncNodeCF(ctx context.Context, adminID int64, n *db.Node) cfSyncResult {
	if n == nil || !n.CFSync {
		return cfSyncResult{Attempted: false, Skipped: true, Message: "未开启 CF 同步"}
	}
	token, _ := db.GetSettingSecret(s.DB, "cf_api_token")
	if strings.TrimSpace(token) == "" {
		msg := "未配置 Cloudflare API Token（请到系统设置填写）"
		_ = db.SetNodeCFSyncResult(s.DB, n.ID, false, "", msg)
		n.CFLastError = msg
		return cfSyncResult{Attempted: true, OK: false, Message: msg}
	}
	zoneID := strings.TrimSpace(n.CFZoneID)
	if zoneID == "" {
		zoneName, _ := db.GetSetting(s.DB, "cf_zone_name")
		zoneName = strings.TrimSpace(zoneName)
		if zoneName == "" {
			msg := "未指定 Zone（条目 cf_zone_id 为空且系统未设默认 Zone）"
			_ = db.SetNodeCFSyncResult(s.DB, n.ID, false, "", msg)
			n.CFLastError = msg
			return cfSyncResult{Attempted: true, OK: false, Message: msg}
		}
		cli := &cloudflare.Client{Token: cloudflare.SanitizeAPIToken(token)}
		if base, _ := db.GetSetting(s.DB, "cf_api_base"); strings.TrimSpace(base) != "" {
			cli.BaseURL = strings.TrimSpace(base)
		}
		id, err := cli.ResolveZoneID(ctx, zoneName)
		if err != nil {
			msg := err.Error()
			_ = db.SetNodeCFSyncResult(s.DB, n.ID, false, "", msg)
			n.CFLastError = msg
			db.WriteAudit(s.DB, adminID, "cf.node.dns.fail", n.RelayHost, msg)
			return cfSyncResult{Attempted: true, OK: false, Message: msg}
		}
		zoneID = id
		_ = db.UpdateNodeCFFields(s.DB, n.ID, db.NodeCFFields{
			BackendIP: n.BackendIP, CFSync: n.CFSync, CFZoneID: zoneID, CFRecordName: n.CFRecordName,
		})
		n.CFZoneID = zoneID
	}

	recordName := cloudflare.RecordNameForHost(n.RelayHost, n.CFRecordName)
	ttlStr, _ := db.GetSetting(s.DB, "cf_ttl")
	ttl := 1
	if t, err := strconv.Atoi(strings.TrimSpace(ttlStr)); err == nil && t > 0 {
		ttl = t
	}

	cli := &cloudflare.Client{Token: cloudflare.SanitizeAPIToken(token)}
	if base, _ := db.GetSetting(s.DB, "cf_api_base"); strings.TrimSpace(base) != "" {
		cli.BaseURL = strings.TrimSpace(base)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rec, err := cli.UpsertARecord(ctx, zoneID, recordName, n.BackendIP, ttl)
	if err != nil {
		msg := err.Error()
		_ = db.SetNodeCFSyncResult(s.DB, n.ID, false, "", msg)
		n.CFLastError = msg
		db.WriteAudit(s.DB, adminID, "cf.node.dns.fail", recordName, msg)
		return cfSyncResult{Attempted: true, OK: false, Message: msg, Record: recordName, IP: n.BackendIP}
	}
	_ = db.SetNodeCFSyncResult(s.DB, n.ID, true, n.BackendIP, "")
	n.CFLastError = ""
	n.CFLastIP = n.BackendIP
	n.CFLastSyncAt = time.Now().Unix()
	db.WriteAudit(s.DB, adminID, "cf.node.dns.update", recordName, n.BackendIP)
	return cfSyncResult{
		Attempted: true,
		OK:        true,
		Message:   "已同步 A 记录",
		IP:        rec.Content,
		Record:    recordName,
	}
}

// apiSetNodeCF configures Cloudflare DNS for a line node's entry domain.
// relay_host stays the stable client-facing name; backend_ip is the live A value.
func (s *Server) apiSetNodeCF(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.NodeType == "composite" {
		jsonErr(w, http.StatusBadRequest, "组合节点请在入口物理节点上配置 CF")
		return
	}
	var body struct {
		BackendIP    string `json:"backend_ip"`
		CFSync       bool   `json:"cf_sync"`
		CFZoneID     string `json:"cf_zone_id"`
		CFRecordName string `json:"cf_record_name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	cf := db.NodeCFFields{
		BackendIP:    strings.TrimSpace(body.BackendIP),
		CFSync:       body.CFSync,
		CFZoneID:     strings.TrimSpace(body.CFZoneID),
		CFRecordName: strings.TrimSpace(body.CFRecordName),
	}
	if err := validateNodeCF(node.RelayHost, cf); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := db.UpdateNodeCFFields(s.DB, id, cf); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	node, _ = db.GetNode(s.DB, id)
	cfResult := s.maybeSyncNodeCF(r.Context(), u.ID, node)
	node, _ = db.GetNode(s.DB, id)
	db.WriteAudit(s.DB, u.ID, "node.set_cf", strconv.FormatInt(id, 10),
		fmt.Sprintf("sync=%v ip=%s", cf.CFSync, cf.BackendIP))
	jsonOK(w, map[string]any{"ok": true, "node": node, "cf_sync": cfResult})
}

// apiSetNodeBackendIP updates only the current IPv4 and re-pushes CF A record.
// relay_host (domain) is unchanged so user links keep working.
func (s *Server) apiSetNodeBackendIP(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.NodeType == "composite" {
		jsonErr(w, http.StatusBadRequest, "组合节点请在入口物理节点上更换 IP")
		return
	}
	var body struct {
		BackendIP string `json:"backend_ip"`
		CFSync    *bool  `json:"cf_sync"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	ip := strings.TrimSpace(body.BackendIP)
	if !cloudflare.IsIPv4(ip) {
		jsonErr(w, http.StatusBadRequest, "当前 IP 必须是 IPv4 地址")
		return
	}
	cfSync := node.CFSync
	if body.CFSync != nil {
		cfSync = *body.CFSync
	}
	if net.ParseIP(strings.TrimSpace(node.RelayHost)) != nil && cfSync {
		jsonErr(w, http.StatusBadRequest, "对外地址是 IP 时不能开启 CF 同步；请先把对外地址改为域名")
		return
	}
	cf := db.NodeCFFields{
		BackendIP: ip, CFSync: cfSync,
		CFZoneID: node.CFZoneID, CFRecordName: node.CFRecordName,
	}
	if err := validateNodeCF(node.RelayHost, cf); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := db.UpdateNodeCFFields(s.DB, id, cf); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	node, _ = db.GetNode(s.DB, id)
	cfResult := s.maybeSyncNodeCF(r.Context(), u.ID, node)
	node, _ = db.GetNode(s.DB, id)
	db.WriteAudit(s.DB, u.ID, "node.set_backend_ip", strconv.FormatInt(id, 10), ip)
	jsonOK(w, map[string]any{"ok": true, "node": node, "cf_sync": cfResult})
}

// apiLookupNodeCF finds the Cloudflare A-record name for this line node's
// 中继 / 当前 IPv4 and returns it so the form can fill 「记录名」. Does not write DNS.
func (s *Server) apiLookupNodeCF(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.NodeType == "composite" {
		jsonErr(w, http.StatusBadRequest, "组合节点请在入口物理节点上配置 CF")
		return
	}
	var body struct {
		IP        string `json:"ip"`
		BackendIP string `json:"backend_ip"`
		CFZoneID  string `json:"cf_zone_id"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil {
			jsonErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
	}
	ip := firstIPv4(body.BackendIP, body.IP, node.BackendIP, node.RelayHost)
	if ip == "" {
		jsonErr(w, http.StatusBadRequest, "请先填写当前 IP 或中继 IP")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	zoneID := strings.TrimSpace(body.CFZoneID)
	if zoneID == "" {
		zoneID = node.CFZoneID
	}
	cli, zid, err := s.cfClientAndZone(ctx, zoneID)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	recs, err := cli.FindARecordsByContent(ctx, zid, ip)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if len(recs) == 0 {
		jsonErr(w, http.StatusNotFound, "Cloudflare 上没有指向 "+ip+" 的 A 记录")
		return
	}
	prefer := node.CFRecordName
	if prefer == "" {
		prefer = node.RelayHost
	}
	chosen := pickARecordByContent(recs, prefer)
	names := cfLookupNames(recs)
	msg := "已根据中继 IP 同步记录名 " + chosen.Name
	if len(names) > 1 {
		msg += "（同 IP 共 " + strconv.Itoa(len(names)) + " 条）"
	}
	jsonOK(w, map[string]any{
		"ok":      true,
		"ip":      ip,
		"record":  chosen.Name,
		"records": names,
		"zone_id": zid,
		"proxied": chosen.Proxied,
		"ttl":     chosen.TTL,
		"message": msg,
	})
}

// apiResyncNodeCF re-pushes the A record without changing other fields.
func (s *Server) apiResyncNodeCF(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if !node.CFSync {
		jsonErr(w, http.StatusBadRequest, "未开启 CF 同步")
		return
	}
	if !cloudflare.IsIPv4(node.BackendIP) {
		jsonErr(w, http.StatusBadRequest, "当前 IP 无效，请先设置 IPv4")
		return
	}
	cfResult := s.maybeSyncNodeCF(r.Context(), u.ID, node)
	node, _ = db.GetNode(s.DB, id)
	jsonOK(w, map[string]any{"ok": true, "node": node, "cf_sync": cfResult})
}

func (s *Server) apiUpdateNodePortRange(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.NodeType == "composite" {
		jsonErr(w, http.StatusBadRequest, "组合节点不支持设置端口范围")
		return
	}
	var body struct {
		PortRange string `json:"port_range"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	spec := strings.TrimSpace(body.PortRange)
	if err := db.ValidatePortRange(spec); err != nil {
		jsonErr(w, http.StatusBadRequest, "端口范围格式错误: "+err.Error())
		return
	}
	if err := db.UpdateNodePortRange(s.DB, id, spec); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.set_port_range", strconv.FormatInt(id, 10), spec)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiSetNodeRateMultiplier(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	// Composite nodes are edited like any other: composite pricing lives on
	// the node's own rate_multiplier column, not on its hop rows.
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	var body struct {
		RateMultiplier float64 `json:"rate_multiplier"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	// 0 is a deliberate free marker (billing accrues no global usage for the
	// node). A negative value is invalid input, not free, so it falls back to the
	// neutral 1.0 rather than persisting as a free 0.
	if body.RateMultiplier < 0 {
		body.RateMultiplier = 1.0
	}
	jsonErr(w, http.StatusBadRequest, "节点计费倍率已取消，倍率只在用户上")
}

func (s *Server) apiSetNodeUnidirectional(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	var body struct {
		Unidirectional bool `json:"unidirectional"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	jsonErr(w, http.StatusBadRequest, "节点单向已取消，单向只在用户上")
}

// Existing rules are left untouched on purpose: the flag gates chain
// derivation (create/edit), not already-expanded hops, mirroring how binding
// mode edits only affect later (re)expansions.
func (s *Server) apiSetNodeNoDirectExit(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	var body struct {
		NoDirectExit bool `json:"no_direct_exit"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if err := db.UpdateNodeNoDirectExit(s.DB, id, body.NoDirectExit); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	label := "允许直接转发"
	if body.NoDirectExit {
		label = "禁止直接转发"
	}
	db.WriteAudit(s.DB, u.ID, "node.set_no_direct_exit", strconv.FormatInt(id, 10), label)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiResyncNode(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if err := s.dispatchToNode(id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"ok": true})
}

// apiResetNodeToken rotates a node's agent credential, returning the fresh
// plaintext secret one time. The old secret is invalidated immediately, so a
// running agent will be rejected on its next reconnect until reconfigured with
// the new token.
func (s *Server) apiResetNodeToken(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	n, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if n.NodeType == "composite" {
		jsonErr(w, http.StatusBadRequest, "组合节点没有 Agent 凭证")
		return
	}
	if n.NodeType == "self" {
		jsonErr(w, http.StatusBadRequest, "本机节点不能重置凭证")
		return
	}
	secret, err := db.ResetNodeSecret(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Kick the live connection too (audit C6): the old credential must
	// stop working now, not whenever the agent happens to reconnect.
	if s.Hub != nil {
		s.Hub.DisconnectNode(id)
	}
	db.WriteAudit(s.DB, u.ID, "node.reset_token", strconv.FormatInt(id, 10), n.Name)
	jsonOK(w, map[string]any{"secret": secret})
}

func (s *Server) apiUpgradeNode(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.NodeType == "self" {
		jsonErr(w, http.StatusBadRequest, "本机节点不能远程升级")
		return
	}
	arch := s.Hub.NodeArch(id)
	art, err := s.loadAgentArtifactFor(arch)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	err = s.Hub.SendUpgrade(id, upgradeFor(node, art, s.upgradePanelURL(id, r), arch))
	// Record the dispatch outcome so the node detail can surface a silent
	// failure later (an acked upgrade whose version never takes).
	status, errText := "acked", ""
	if err != nil {
		status, errText = "error", err.Error()
	}
	db.RecordUpgradeResult(s.DB, id, art.Version, status, errText)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.upgrade", strconv.FormatInt(id, 10), art.Version)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiDeleteNode(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	node, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if node.NodeType == "self" {
		jsonErr(w, http.StatusBadRequest, "本机节点不能删除")
		return
	}
	if node.NodeType == "composite" {
		// A composite is logical: it never appears as a physical hop, so it can't
		// be spliced out of a chain the way a physical mid-hop can. A rule running
		// through a deleted composite (as entry or middle layer) therefore can't
		// survive — delete those rules and re-push their sibling physical nodes so
		// the composite's children don't keep stale kernel state (the FK cascade
		// alone would drop the rules but never touch the children).
		rerun, err := db.DeleteRulesUsingNode(s.DB, id)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := db.DeleteNode(s.DB, id); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "node.delete", strconv.FormatInt(id, 10), "")
		s.apiDispatchFanout(rerun)
		jsonOK(w, map[string]any{"ok": true})
		return
	}
	// A physical node: re-wire the rules it participated in, splicing it out of
	// each chain (its hop rows FK-cascade away on delete, and rewire
	// re-materializes the surviving hops onto their new neighbors).
	affectedRules, _ := db.RulesReferencingNode(s.DB, id)
	if err := db.DeleteNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.delete", strconv.FormatInt(id, 10), "")
	s.apiRewireRules(affectedRules)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiToggleNode(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	n, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if n.NodeType == "self" {
		jsonErr(w, http.StatusBadRequest, "本机节点不能停用")
		return
	}
	if err := db.ToggleNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.toggle", strconv.FormatInt(id, 10), "")
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiUpdateNodeOwner(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	var body struct {
		OwnerID *int64 `json:"owner_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.OwnerID != nil {
		if _, err := db.GetUserByID(s.DB, *body.OwnerID); err != nil {
			jsonErr(w, http.StatusBadRequest, "用户不存在")
			return
		}
	}
	if err := db.UpdateNodeOwner(s.DB, id, body.OwnerID); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ownerStr := "nil"
	if body.OwnerID != nil {
		ownerStr = strconv.FormatInt(*body.OwnerID, 10)
	}
	db.WriteAudit(s.DB, u.ID, "node.set_owner", strconv.FormatInt(id, 10), ownerStr)
	jsonOK(w, map[string]any{"ok": true})
}

// apiReorderNodes persists the manual node display order from a drag-and-drop
// reorder in the admin node list.
func (s *Server) apiReorderNodes(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if err := db.ReorderNodes(s.DB, body.IDs); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "node.reorder", "", "")
	jsonOK(w, map[string]any{"ok": true})
}

// apiReorderUsers persists the manual user display order from a drag-and-drop
// reorder in the admin user list.
func (s *Server) apiReorderUsers(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if err := db.ReorderUsers(s.DB, body.IDs); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "user.reorder", "", "")
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiResyncAllNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var ok, fail int
	for _, n := range nodes {
		// Composite nodes have no agent of their own to dispatch to; skipping
		// them mirrors apiUpgradeAllNodes below and avoids stamping a spurious
		// dispatch-failure into their last_error.
		if n.NodeType == "composite" {
			continue
		}
		if err := s.dispatchToNode(n.ID); err != nil {
			fail++
		} else {
			ok++
		}
	}
	jsonOK(w, map[string]any{"ok": true, "synced": ok, "failed": fail})
}

func (s *Server) apiUpgradeAllNodes(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	fallbackURL := panelBaseURL(s.DB, r)
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var pushed, skipped, fail int
	for _, n := range nodes {
		if n.NodeType == "composite" || n.NodeType == "self" || n.Disabled {
			continue
		}
		arch := s.Hub.NodeArch(n.ID)
		art, err := s.loadAgentArtifactFor(arch)
		if err != nil {
			db.RecordUpgradeResult(s.DB, n.ID, serverVersion(), "error", err.Error())
			fail++
			continue
		}
		// Already on the target binary — do not re-push or wait.
		if n.AgentSHA != "" && n.AgentSHA == art.SHA {
			skipped++
			continue
		}
		// Fire-and-forget: the agent downloads over HTTP. Waiting for each
		// ACK here used to serialize N × 4 minutes and freeze the button.
		panelURL := s.Hub.NodeOrigin(n.ID)
		if panelURL == "" {
			panelURL = fallbackURL
		}
		err = s.Hub.DispatchUpgrade(n.ID, upgradeFor(n, art, panelURL, arch))
		status, errText := "acked", ""
		if err != nil {
			status, errText = "error", err.Error()
			fail++
		} else {
			pushed++
		}
		db.RecordUpgradeResult(s.DB, n.ID, art.Version, status, errText)
	}
	db.WriteAudit(s.DB, u.ID, "node.upgrade_all", "", fmt.Sprintf("pushed=%d skipped=%d fail=%d", pushed, skipped, fail))
	jsonOK(w, map[string]any{"ok": true, "upgraded": pushed, "pushed": pushed, "skipped": skipped, "failed": fail})
}

func (s *Server) upgradePanelURL(nodeID int64, r *http.Request) string {
	if s.Hub != nil {
		if origin := s.Hub.NodeOrigin(nodeID); origin != "" {
			return origin
		}
	}
	return panelBaseURL(s.DB, r)
}

// --- Settings ---

const (
	defaultPanelLeaseHours = 24
	minPanelLeaseHours     = 1
	maxPanelLeaseHours     = 168
)

func parsePanelLeaseHours(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < minPanelLeaseHours {
		return defaultPanelLeaseHours
	}
	if n > maxPanelLeaseHours {
		return maxPanelLeaseHours
	}
	return n
}

func panelLeaseHoursFromDB(database *sql.DB) int {
	s, _ := db.GetSetting(database, "panel_lease_hours")
	return parsePanelLeaseHours(s)
}

func poolSizeFromDB(database *sql.DB) int {
	poolSizeStr, _ := db.GetSetting(database, "pool_size")
	poolSize := 4
	if n, err := strconv.Atoi(poolSizeStr); err == nil && n >= 0 {
		poolSize = n
	}
	return poolSize
}

func (s *Server) monitorURL() string {
	v, _ := db.GetSetting(s.DB, "monitor_url")
	return strings.TrimSpace(v)
}

func (s *Server) panelSkin() string {
	v, _ := db.GetSetting(s.DB, "panel_skin")
	skin, err := normalizePanelSkin(v)
	if err != nil {
		return "xuan"
	}
	return skin
}

// normalizePanelSkin: xuan = cream paper (default), porcelain = white card,
// pixel = hard-edge glaze on the same cream paper, hud = dark avionics lock.
func normalizePanelSkin(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "xuan", "paper", "cream":
		return "xuan", nil
	case "porcelain":
		return "porcelain", nil
	case "pixel", "dot", "glaze":
		return "pixel", nil
	case "hud":
		return "hud", nil
	default:
		return "", errors.New("面板外观只支持宣纸、瓷白、点阵或航电")
	}
}

// normalizeMonitorURL accepts a blank value (clears the sidebar link) or an
// absolute http(s) URL. javascript:/data:/relative paths are rejected so the
// admin sidebar never opens a non-http target.
func normalizeMonitorURL(raw string) (string, error) {
	return normalizeHTTPURL(raw, "监控地址")
}

// auditURLMarker reduces a URL to its host for audit logs (audit
// B5): full subscription / webhook URLs carry credentials in path
// or query and must never land in the audit table, which is both
// admin-searchable and shipped inside every backup/export.
func auditURLMarker(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		if raw == "" {
			return "cleared"
		}
		return "set"
	}
	return "host:" + u.Host
}

func normalizeAlertWebhook(raw string) (string, error) {
	// Audit A7: the webhook is POSTed node-event JSON by an
	// unguarded client before this fix; require https at save time
	// (the dial itself is guarded in node_alerts.go), and refuse a
	// literal non-public host outright.
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("告警地址必须是 https:// 开头的完整 URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("告警地址只支持 https")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		if err := netguard.CheckIP(ip, netguard.TierUser); err != nil {
			return "", fmt.Errorf("告警地址不允许指向非公网地址: %v", err)
		}
	}
	return s, nil
}

func normalizeHTTPURL(raw, what string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("%s必须是 http:// 或 https:// 开头的完整 URL", what)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%s只支持 http/https", what)
	}
	u.Scheme = scheme
	return u.String(), nil
}

func (s *Server) apiGetSettings(w http.ResponseWriter, r *http.Request) {
	panelURL, _ := db.GetSetting(s.DB, "panel_url")
	panelName, _ := db.GetSetting(s.DB, "panel_name")
	showRate, _ := db.GetSetting(s.DB, "show_rate_to_user")
	poolSize := poolSizeFromDB(s.DB)
	cfToken, _ := db.GetSettingSecret(s.DB, "cf_api_token")
	cfZone, _ := db.GetSetting(s.DB, "cf_zone_name")
	cfTTLStr, _ := db.GetSetting(s.DB, "cf_ttl")
	cfTTL := 1
	if n, err := strconv.Atoi(strings.TrimSpace(cfTTLStr)); err == nil && n > 0 {
		cfTTL = n
	}
	// Never echo the full token; only whether it is set + a short prefix for UI.
	cfConfigured := strings.TrimSpace(cfToken) != ""
	cfPrefix := ""
	if cfConfigured {
		t := strings.TrimSpace(cfToken)
		if len(t) > 8 {
			cfPrefix = t[:4] + "…" + t[len(t)-4:]
		} else {
			cfPrefix = "****"
		}
	}
	unattrMB := 100
	if v, _ := db.GetSetting(s.DB, "unattr_alert_threshold_mb"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			unattrMB = n
		}
	}
	drH, drM := s.dailyReportTime()
	logoName, _ := db.GetSetting(s.DB, panelLogoSetting)
	tgToken, _ := db.GetSettingSecret(s.DB, "alert_telegram_bot_token")
	tgConfigured, tgPrefix := maskedSecret(tgToken)
	tgChat, _ := db.GetSetting(s.DB, "alert_telegram_chat_id")
	webhook, _ := db.GetSetting(s.DB, "alert_webhook_url")
	po0FW, _ := db.GetSettingSecret(s.DB, po0FWSettingKey)
	po0Entries := po0FWEntriesFromStored(po0FW)
	jsonOK(w, map[string]any{
		"panel_url": panelURL, "panel_name": panelName,
		"logo_url":          logoURLFor(logoName),
		"show_rate_to_user": showRate == "1", "pool_size": poolSize,
		"traffic_ledger_only":       db.TrafficLedgerOnly(s.DB),
		"panel_lease_hours":         panelLeaseHoursFromDB(s.DB),
		"monitor_url":               s.monitorURL(),
		"panel_skin":                s.panelSkin(),
		"cf_token_configured":       cfConfigured,
		"cf_token_prefix":           cfPrefix,
		"cf_zone_name":              cfZone,
		"cf_ttl":                    cfTTL,
		"alert_webhook_url":         webhook,
		"alert_telegram_configured": tgConfigured,
		"alert_telegram_prefix":     tgPrefix,
		"alert_telegram_chat_id":    tgChat,
		"po0_fw_configured":         len(po0Entries) > 0,
		"po0_fw_entries":            po0Entries,
		"autoswitch":                s.autoswitchSettingsView(),
		"unattr_alert_threshold_mb": unattrMB,
		"daily_report_time":         fmt.Sprintf("%02d:%02d", drH, drM),
		"daily_report_enabled":      s.dailyReportEnabled(),
	})
}

func (s *Server) apiSaveSettings(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		PanelURL          string  `json:"panel_url"`
		PanelName         *string `json:"panel_name"`
		ShowRateToUser    *bool   `json:"show_rate_to_user"`
		TrafficLedgerOnly *bool   `json:"traffic_ledger_only"`
		PoolSize          *int    `json:"pool_size"`
		PanelLeaseHours   *int    `json:"panel_lease_hours"`
		MonitorURL        *string `json:"monitor_url"`
		PanelSkin         *string `json:"panel_skin"`
		// Cloudflare: empty token string means "leave unchanged"; explicit clear via cf_clear_token.
		CFAPIToken          *string `json:"cf_api_token"`
		CFClearToken        bool    `json:"cf_clear_token"`
		CFZoneName          *string `json:"cf_zone_name"`
		CFTTL               *int    `json:"cf_ttl"`
		AlertWebhookURL     *string `json:"alert_webhook_url"`
		AlertTelegramToken  *string `json:"alert_telegram_token"`
		AlertClearTelegram  bool    `json:"alert_clear_telegram"`
		AlertTelegramChatID *string `json:"alert_telegram_chat_id"`
		// Po0 firewall credentials, one row per machine. Absent means leave unchanged.
		Po0FWItems []po0FWItem `json:"po0_fw_items"`
		Po0FWSet   bool        `json:"po0_fw_set"`
		Po0ClearFW bool        `json:"po0_clear_fw"`
		// Multi-line auto-switch parameters. Absent means leave unchanged.
		Autoswitch *autoswitchSettingsIn `json:"autoswitch"`
		// Batch A (v0.26.8): unattributed alert threshold + daily report.
		UnattrAlertThresholdMB *int    `json:"unattr_alert_threshold_mb"`
		DailyReportTime        *string `json:"daily_report_time"`
		DailyReportEnabled     *bool   `json:"daily_report_enabled"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	// Persist a scheme-normalized URL so upgrade download links and install
	// snippets never see bare "host:port" (invalid as an absolute URL).
	savedPanelURL := normalizePanelBaseURL(body.PanelURL)
	if err := db.SetSetting(s.DB, "panel_url", savedPanelURL); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "settings.panel_url", savedPanelURL, "")
	if body.PanelName != nil {
		name := strings.TrimSpace(*body.PanelName)
		if err := db.SetSetting(s.DB, "panel_name", name); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.panel_name", name, "")
	}
	if body.ShowRateToUser != nil {
		val := ""
		if *body.ShowRateToUser {
			val = "1"
		}
		if err := db.SetSetting(s.DB, "show_rate_to_user", val); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.TrafficLedgerOnly != nil {
		val := ""
		if *body.TrafficLedgerOnly {
			val = "1"
		}
		if err := db.SetSetting(s.DB, "traffic_ledger_only", val); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.traffic_ledger_only", val, "")
	}
	if body.PoolSize != nil {
		ps := *body.PoolSize
		if ps < 0 || ps > 64 {
			jsonErr(w, http.StatusBadRequest, "pool_size 必须在 0-64 之间")
			return
		}
		if err := db.SetSetting(s.DB, "pool_size", strconv.Itoa(ps)); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.PanelLeaseHours != nil {
		h := *body.PanelLeaseHours
		if h < minPanelLeaseHours || h > maxPanelLeaseHours {
			jsonErr(w, http.StatusBadRequest, "面板离线租约必须在 1–168 小时之间")
			return
		}
		if err := db.SetSetting(s.DB, "panel_lease_hours", strconv.Itoa(h)); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.panel_lease_hours", strconv.Itoa(h), "")
	}
	if body.MonitorURL != nil {
		mon, err := normalizeMonitorURL(*body.MonitorURL)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := db.SetSetting(s.DB, "monitor_url", mon); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.monitor_url", mon, "")
	}
	if body.PanelSkin != nil {
		skin, err := normalizePanelSkin(*body.PanelSkin)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := db.SetSetting(s.DB, "panel_skin", skin); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.panel_skin", skin, "")
	}
	if body.UnattrAlertThresholdMB != nil {
		n := *body.UnattrAlertThresholdMB
		if n < 1 || n > 1024*1024 {
			jsonErr(w, http.StatusBadRequest, "未归属告警阈值需在 1-1048576 MB 之间")
			return
		}
		if err := db.SetSetting(s.DB, "unattr_alert_threshold_mb", strconv.Itoa(n)); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.unattr_alert_threshold_mb", strconv.Itoa(n), "")
	}
	if body.DailyReportTime != nil {
		t := strings.TrimSpace(*body.DailyReportTime)
		parts := strings.Split(t, ":")
		ok := false
		if len(parts) == 2 {
			h, e1 := strconv.Atoi(parts[0])
			m, e2 := strconv.Atoi(parts[1])
			ok = e1 == nil && e2 == nil && h >= 0 && h <= 23 && m >= 0 && m <= 59
			if ok {
				t = fmt.Sprintf("%02d:%02d", h, m)
			}
		}
		if !ok {
			jsonErr(w, http.StatusBadRequest, "日报时间需为 HH:MM")
			return
		}
		if err := db.SetSetting(s.DB, "daily_report_time", t); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.daily_report_time", t, "")
	}
	if body.DailyReportEnabled != nil {
		val := "0"
		if *body.DailyReportEnabled {
			val = "1"
		}
		if err := db.SetSetting(s.DB, "daily_report_enabled", val); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.Autoswitch != nil {
		if err := s.saveAutoswitchSettings(body.Autoswitch); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.autoswitch", "updated", "")
	}
	if body.PoolSize != nil || body.PanelLeaseHours != nil {
		s.Hub.BroadcastConfigUpdate(poolSizeFromDB(s.DB), panelLeaseHoursFromDB(s.DB)*3600)
	}
	if body.CFClearToken {
		if err := db.SetSettingSecret(s.DB, "cf_api_token", ""); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.cf_token", "cleared", "")
	} else if body.CFAPIToken != nil {
		tok := strings.TrimSpace(*body.CFAPIToken)
		// Empty means leave unchanged (UI password-style field).
		if tok != "" {
			tok = cloudflare.SanitizeAPIToken(tok)
			if err := db.SetSettingSecret(s.DB, "cf_api_token", tok); err != nil {
				jsonErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			db.WriteAudit(s.DB, u.ID, "settings.cf_token", "updated", "")
		}
	}
	if body.CFZoneName != nil {
		z := strings.TrimSpace(strings.ToLower(*body.CFZoneName))
		if err := db.SetSetting(s.DB, "cf_zone_name", z); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.cf_zone", z, "")
	}
	if body.AlertWebhookURL != nil {
		hook, err := normalizeAlertWebhook(*body.AlertWebhookURL)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := db.SetSetting(s.DB, "alert_webhook_url", hook); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.alert_webhook", auditURLMarker(hook), "")
	}
	if body.AlertClearTelegram {
		if err := db.SetSettingSecret(s.DB, "alert_telegram_bot_token", ""); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.alert_telegram", "cleared", "")
	} else if body.AlertTelegramToken != nil {
		tok, err := normalizeTelegramToken(*body.AlertTelegramToken)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if tok != "" {
			if err := db.SetSettingSecret(s.DB, "alert_telegram_bot_token", tok); err != nil {
				jsonErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			db.WriteAudit(s.DB, u.ID, "settings.alert_telegram", "updated", "")
		}
	}
	if body.Po0ClearFW {
		if err := db.SetSettingSecret(s.DB, po0FWSettingKey, ""); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = db.SetSetting(s.DB, po0FWModuleKeySetting, "")
		db.WriteAudit(s.DB, u.ID, "settings.po0_fw", "cleared", "")
	} else if body.Po0FWSet {
		prev, _ := db.GetSettingSecret(s.DB, po0FWSettingKey)
		existing := parsePo0FWStored(prev)
		stored, entries, err := mergePo0FW(existing, body.Po0FWItems)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := db.SetSettingSecret(s.DB, po0FWSettingKey, stored); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if stored == "" {
			_ = db.SetSetting(s.DB, po0FWModuleKeySetting, "")
		}
		db.WriteAudit(s.DB, u.ID, "settings.po0_fw", "updated", strconv.Itoa(len(entries)))
	}
	if body.AlertTelegramChatID != nil {
		chat, err := normalizeTelegramChat(*body.AlertTelegramChatID)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := db.SetSetting(s.DB, "alert_telegram_chat_id", chat); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "settings.alert_telegram_chat", chat, "")
	}
	if body.CFTTL != nil {
		ttl := *body.CFTTL
		if ttl < 1 {
			jsonErr(w, http.StatusBadRequest, "cf_ttl 至少为 1（1=Auto）")
			return
		}
		if err := db.SetSetting(s.DB, "cf_ttl", strconv.Itoa(ttl)); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	jsonOK(w, map[string]any{"ok": true})
}

// Node role is a bitmask so a node can be both a rule exit ("落地") and appear
// in the user's own proxy list ("直连") at the same time.
const (
	roleLanding = 1
	roleDirect  = 2
	roleMask    = roleLanding | roleDirect
)

func (s *Server) apiGetNodeRoles(w http.ResponseWriter, r *http.Request) {
	val, _ := db.GetSetting(s.DB, "node_roles")
	roles := map[string]int{}
	if val != "" {
		var raw map[string]json.RawMessage
		json.Unmarshal([]byte(val), &raw)
		for k, v := range raw {
			var n int
			if err := json.Unmarshal(v, &n); err == nil {
				if n &= roleMask; n != 0 {
					roles[k] = n
				}
				continue
			}
			// Pre-bitmask data stored the role as the string 'landing'/'direct'.
			var str string
			if err := json.Unmarshal(v, &str); err == nil {
				switch str {
				case "landing":
					roles[k] = roleLanding
				case "direct":
					roles[k] = roleDirect
				}
			}
		}
	}
	jsonOK(w, map[string]any{"roles": roles})
}

func (s *Server) apiSetNodeRoles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Roles map[string]int `json:"roles"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	clean := make(map[string]int)
	for k, v := range body.Roles {
		if v &= roleMask; v != 0 {
			clean[k] = v
		}
	}
	b, _ := json.Marshal(clean)
	if err := db.SetSetting(s.DB, "node_roles", string(b)); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"ok": true})
}

// --- Rules ---

func (s *Server) apiListRules(w http.ResponseWriter, r *http.Request) {
	var rules []*db.Rule
	var err error
	if raw := r.URL.Query().Get("owner_ids"); raw != "" {
		var ids []int64
		for _, part := range strings.Split(raw, ",") {
			if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil {
				ids = append(ids, id)
			}
		}
		rules, err = db.ListRulesByOwnerIDs(s.DB, ids)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		rules, err = db.ListAllRules(s.DB)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := db.FillRuleTraffic(s.DB, rules); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.ResolveCompositeAll(s.DB, nodes)
	nodeByID := buildMap(nodes, func(n *db.Node) int64 { return n.ID })
	allUsers, err := db.ListUsers(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	byID := make(map[int64]*db.User, len(allUsers))
	userList := make([]map[string]any, 0, len(allUsers))
	for _, u := range allUsers {
		byID[u.ID] = u
		userList = append(userList, map[string]any{"id": u.ID, "username": u.Username})
	}
	// Per-owner landing index from the materialized landing set — the same
	// table that drives metering, so the badge matches billing. One query
	// covers every owner. withURI=true so admin list "复制" can put the
	// user's proxy link on the clipboard.
	ownerSeen := map[int64]bool{}
	var ownerIDs []int64
	for _, rl := range rules {
		if rl.OwnerID.Valid && !ownerSeen[rl.OwnerID.Int64] {
			ownerSeen[rl.OwnerID.Int64] = true
			ownerIDs = append(ownerIDs, rl.OwnerID.Int64)
		}
	}
	idxByOwner := s.landingIndexesFromDB(ownerIDs)
	ruleIDs := make([]int64, len(rules))
	for i, rl := range rules {
		ruleIDs[i] = rl.ID
	}
	hopsByRule, err := db.ListRuleHopsByRuleIDs(s.DB, ruleIDs)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]ruleListItem, 0, len(rules))
	for _, rl := range rules {
		oname := ""
		var idx map[string]landing.Node
		if rl.OwnerID.Valid {
			if u := byID[rl.OwnerID.Int64]; u != nil {
				oname = u.Username
			}
			idx = idxByOwner[rl.OwnerID.Int64]
		}
		item := buildRuleListItemFromHops(rl, oname, hopsByRule[rl.ID], nodeByID)
		item.classifyExit(idx, true)
		if n := nodeByID[rl.NodeID]; n != nil {
			item.RateMultiplier = n.RateMultiplier
		} else {
			item.RateMultiplier = 1
		}
		item.BillingRate = 1
		if rl.OwnerID.Valid {
			if u := byID[rl.OwnerID.Int64]; u != nil && u.BillingRate > 0 {
				item.BillingRate = u.BillingRate
			}
		}
		views = append(views, item)
	}
	s.fillRuleChains(views, nodeByID)
	s.fillLineGroupBadges(views)
	jsonOK(w, map[string]any{"rules": views, "nodes": nodes, "users": userList})
}

func (s *Server) apiCreateRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		NodeID    int64  `json:"node_id"`
		OwnerID   *int64 `json:"owner_id,omitempty"`
		Name      string `json:"name"`
		Proto     string `json:"proto"`
		Exit      string `json:"exit"`
		EntryPort int    `json:"entry_port"`
		Comment   string `json:"comment"`
		// ExitMode is the exit-segment forwarding mode: the only hop of a
		// single-node rule, or the last hop of a composite chain (whose
		// inter-node hops take their modes from the node config). Mode is its
		// legacy alias honored for single-node rules only — see hopsForChain.
		Mode     string `json:"mode"`
		ExitMode string `json:"exit_mode"`
		Hops     []struct {
			NodeID int64  `json:"node_id"`
			Mode   string `json:"mode"`
		} `json:"hops"`
		// ViaNodeIDs is the ordered middle-layer path. A pointer tells "not
		// sent" (edits keep the stored path — old clients must not silently
		// strip layers) apart from an explicit empty list (clear the layers).
		ViaNodeIDs *[]int64 `json:"via_node_ids"`
		// EntryFamily selects the entry endpoint's IP family: "v4" (default),
		// "v6", or "both". Empty defaults to "v4".
		EntryFamily string `json:"entry_family"`
		// Via marks the request's origin surface ("topology-drag" when the
		// change came from a topology drag); it only lands in the audit
		// detail and never changes validation.
		Via string `json:"via"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	name := strings.TrimSpace(body.Name)
	proto := strings.ToLower(strings.TrimSpace(body.Proto))
	if name == "" || !validRuleProto(proto) {
		jsonErr(w, http.StatusBadRequest, "名称必填，协议须为 tcp、udp 或 tcp+udp")
		return
	}
	exitHost, exitPort, err := parseExit(body.Exit)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateExitTarget(exitHost, netguard.TierAdmin); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entryFamily, err := normalizeEntryFamily(body.EntryFamily)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}

	var hops []db.HopInput
	// vias is the persisted middle-layer path; only the entry-node branch
	// derives a chain from it, so an explicit-hops request keeps it empty.
	var vias []int64

	if len(body.Hops) > 0 {
		// Explicit hops: an admin-only escape hatch for arbitrary chains, so role
		// and binding-edge fitness are intentionally not enforced here. The
		// no_direct_exit invariant is a hard safety rule and still applies — a
		// node that forbids launching the exit must not be seated at the exit
		// even on this path.
		hops = make([]db.HopInput, len(body.Hops))
		for i, h := range body.Hops {
			hops[i] = db.HopInput{NodeID: h.NodeID, Mode: h.Mode, ViaNodeID: h.NodeID}
		}
		if name, bad := s.exitHopForbidsDirect(hops); bad {
			jsonErr(w, http.StatusBadRequest, fmt.Sprintf("节点 %s 禁止直接转发，必须在其后选择线路层", name))
			return
		}
	} else if body.NodeID > 0 {
		vias = viasOf(body.ViaNodeIDs)
		derived, _, derr := s.hopsForChain(body.NodeID, vias, body.Mode, body.ExitMode)
		if derr != nil {
			jsonErr(w, http.StatusBadRequest, derr.Error())
			return
		}
		hops = derived
	} else {
		jsonErr(w, http.StatusBadRequest, "需指定 node_id 或 hops")
		return
	}

	if len(hops) == 0 {
		jsonErr(w, http.StatusBadRequest, "至少需要一跳")
		return
	}
	if body.EntryPort > 0 {
		hops[0].DesiredPort = body.EntryPort
	}

	tx, err := s.DB.Begin()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()

	// Determine the rule header's node_id: use the entry hop's node when the
	// caller didn't supply an explicit node_id (e.g. when hops are given directly).
	ruleNodeID := body.NodeID
	if ruleNodeID == 0 && len(hops) > 0 {
		ruleNodeID = hops[0].NodeID
	}

	// Rules created through the admin API are admin-managed: bind them to the
	// creating admin so ownership listings and traffic accounting have a
	// subject (this route group is admin-only). When owner_id is explicitly
	// set to a user's ID, the rule is bound to that user — e.g. for speed
	// limit shaping which keys on the rule owner's grant.
	ownerID := sql.NullInt64{Int64: u.ID, Valid: true}
	if body.OwnerID != nil && *body.OwnerID > 0 {
		if _, err := db.GetUserByID(s.DB, *body.OwnerID); err != nil {
			jsonErr(w, http.StatusBadRequest, "指定的用户不存在")
			return
		}
		ownerID = sql.NullInt64{Int64: *body.OwnerID, Valid: true}
	}
	rl := &db.Rule{
		NodeID:      ruleNodeID,
		OwnerID:     ownerID,
		Name:        name,
		Proto:       proto,
		ExitHost:    exitHost,
		ExitPort:    exitPort,
		Comment:     strings.TrimSpace(body.Comment),
		EntryFamily: entryFamily,
		ViaNodeIDs:  vias,
	}
	id, err := db.CreateRule(tx, rl)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rl.ID = id

	entry, entryV6, affected, err := db.RegenerateRule(tx, rl, hops, nil)
	if err != nil {
		jsonRegenerateErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "rule.create", strconv.FormatInt(id, 10), name)
	s.apiDispatchFanout(affected)
	jsonOK(w, map[string]any{"rule": rl, "entry": entry, "entry_v6": entryV6})
}

func (s *Server) apiGetRule(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	rl, err := db.GetRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err := db.FillRuleTraffic(s.DB, []*db.Rule{rl}); err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则流量失败: "+err.Error())
		return
	}
	hops, err := db.ListRuleHops(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则路径失败: "+err.Error())
		return
	}
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点失败: "+err.Error())
		return
	}
	db.ResolveCompositeRelayStack(s.DB, nodes)
	nodeByID := buildMap(nodes, func(n *db.Node) int64 { return n.ID })
	ownerName := ""
	var idx map[string]landing.Node
	billingRate := 1.0
	if rl.OwnerID.Valid {
		if u, e := db.GetUserByID(s.DB, rl.OwnerID.Int64); e == nil {
			ownerName = u.Username
			idx, err = s.landingIndexFromDBChecked(rl.OwnerID.Int64)
			if err != nil {
				jsonErr(w, http.StatusInternalServerError, "读取落地节点失败: "+err.Error())
				return
			}
			if u.BillingRate > 0 {
				billingRate = u.BillingRate
			}
		}
	}
	item := buildRuleListItemFromHops(rl, ownerName, hops, nodeByID)
	item.classifyExit(idx, true)
	if n := nodeByID[rl.NodeID]; n != nil {
		item.RateMultiplier = n.RateMultiplier
	} else {
		item.RateMultiplier = 1
	}
	item.BillingRate = billingRate
	{
		views := []ruleListItem{item}
		s.fillLineGroupBadges(views)
		item = views[0]
	}
	jsonOK(w, map[string]any{
		"rule": item, "hops": hops, "nodes": nodes, "node_by_id": nodeByID, "users": s.listUsersBrief(),
	})
}

// expandSegment expands one logical node into its physical hops: a single node
// is itself; a composite is its ordered children with the config's inter-node
// modes. Every hop carries the segment's logical node id for provenance. Mode
// of the segment's tail hop is left as stored (dormant for composites) — the
// chain assembler overwrites it with the junction edge mode or the rule's
// exit mode.
func (s *Server) expandSegment(nodeID int64) ([]db.HopInput, bool, error) {
	node, err := db.GetNode(s.DB, nodeID)
	if err != nil {
		return nil, false, fmt.Errorf("节点不存在")
	}
	if node.NodeType == "composite" {
		nh, _ := db.ListNodeHops(s.DB, nodeID)
		if len(nh) == 0 {
			return nil, true, fmt.Errorf("组合节点无子节点")
		}
		hops := make([]db.HopInput, len(nh))
		for i, h := range nh {
			hops[i] = db.HopInput{NodeID: h.HopNodeID, Mode: h.Mode, ViaNodeID: nodeID}
		}
		return hops, true, nil
	}
	return []db.HopInput{{NodeID: nodeID, Mode: "", ViaNodeID: nodeID}}, false, nil
}

// hopsForChain assembles a rule's physical chain: the entry segment followed
// by each middle-layer (via) segment. At a non-final junction a single-node
// segment's tail takes the binding edge's mode, while a composite segment
// mid-chain keeps its own configured last-hop mode (the composite owns how its
// exit leg forwards; the edge is only checked for reachability). The final hop
// takes the rule's exitMode (empty falls back to singleMode for a bare
// single-node chain — the legacy alias — else the kernel default). The entry node must
// carry the entry role, and every via must carry the via role and be
// reachable from its predecessor through a binding edge — this is the
// authoritative check, since a picker filtering the UI's node list is only
// a convenience and grants alone don't imply role fitness. Grants remain the
// caller's policy. The composite flag tells edit handlers which fields count
// as an explicit exit-mode request: any chain beyond a bare single node never
// honors the legacy mode alias.
// validateCompositeChildren rejects a composite whose member is missing or is
// itself a composite. Composites are flat combos of single nodes; a nested
// composite would put a composite id into rule_hops.node_id at expansion time,
// where no agent exists to serve it. The composite editors already offer only
// single nodes — this is the authoritative server-side guard for direct API use.
func (s *Server) validateCompositeChildren(childIDs []int64) error {
	seen := make(map[int64]struct{}, len(childIDs))
	for _, cid := range childIDs {
		if _, ok := seen[cid]; ok {
			return fmt.Errorf("组合节点不能重复包含同一子节点")
		}
		seen[cid] = struct{}{}
		n, err := db.GetNode(s.DB, cid)
		if err != nil {
			return fmt.Errorf("子节点 %d 不存在", cid)
		}
		if n.NodeType == "composite" {
			return fmt.Errorf("组合节点不能嵌套组合节点（%s）", n.Name)
		}
		if n.NodeType == "self" {
			return fmt.Errorf("组合节点不能包含本机节点（%s）", n.Name)
		}
	}
	return nil
}

// exitHopForbidsDirect reports whether the chain's final physical hop is a
// no_direct_exit node (which would launch the exit segment it is forbidden to
// launch), returning that node's name. Shared by the derived and explicit-hops
// rule-building paths so neither can seat a no-direct-exit node at the exit.
func (s *Server) exitHopForbidsDirect(hops []db.HopInput) (string, bool) {
	if len(hops) == 0 {
		return "", false
	}
	n, err := db.GetNode(s.DB, hops[len(hops)-1].NodeID)
	if err != nil {
		return "", false // a missing node is caught downstream by RegenerateRule
	}
	return n.Name, n.NoDirectExit
}

func (s *Server) hopsForChain(entryID int64, vias []int64, singleMode, exitMode string) ([]db.HopInput, bool, error) {
	entryNode, err := db.GetNode(s.DB, entryID)
	if err != nil {
		return nil, false, fmt.Errorf("节点不存在")
	}
	if entryNode.Roles&db.NodeRoleEntry == 0 {
		return nil, false, fmt.Errorf("节点 %s 不是入口", entryNode.Name)
	}
	hops, entryComposite, err := s.expandSegment(entryID)
	if err != nil {
		return nil, false, err
	}
	prev := entryID
	prevComposite := entryComposite
	for _, viaID := range vias {
		viaNode, err := db.GetNode(s.DB, viaID)
		if err != nil {
			return nil, true, fmt.Errorf("中间层节点不存在")
		}
		if viaNode.Roles&db.NodeRoleVia == 0 {
			return nil, true, fmt.Errorf("节点 %s 不是中间层", viaNode.Name)
		}
		edge, err := db.GetNodeBinding(s.DB, prev, viaID)
		if err != nil {
			return nil, true, fmt.Errorf("中间层 %s 未绑定到所选上游", viaNode.Name)
		}
		seg, viaComposite, err := s.expandSegment(viaID)
		if err != nil {
			return nil, true, err
		}
		// The junction is the leg from the previous segment's tail into this
		// segment's head. A single-node previous segment takes the binding edge's
		// mode for that leg. A composite previous segment sitting mid-chain owns
		// how its own exit leg forwards — its last hop keeps the mode configured
		// in the composite, so we don't overwrite it with the edge. The binding
		// edge is still required for reachability; only its mode defers here.
		if !prevComposite {
			hops[len(hops)-1].Mode = edge.Mode
		}
		hops = append(hops, seg...)
		prev = viaID
		prevComposite = viaComposite
	}
	// The physical node that actually launches the exit segment is the last hop,
	// which for a composite tail is its last child — not the logical tail node.
	// A no_direct_exit node may never launch the exit, so the chain must cascade
	// further. Checked here — not in the picker — so a hand-crafted request can't
	// bypass it.
	if name, bad := s.exitHopForbidsDirect(hops); bad {
		return nil, len(vias) > 0, fmt.Errorf("节点 %s 禁止直接转发，必须在其后选择线路层", name)
	}
	composite := entryComposite || len(vias) > 0
	mode := exitMode
	if mode == "" && !composite {
		mode = singleMode
	}
	hops[len(hops)-1].Mode = mode
	return hops, composite, nil
}

func (s *Server) apiUpdateRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	rl, err := db.GetRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	var body struct {
		NodeID    int64  `json:"node_id"`
		OwnerID   *int64 `json:"owner_id,omitempty"`
		Name      string `json:"name"`
		Proto     string `json:"proto"`
		Exit      string `json:"exit"`
		EntryPort int    `json:"entry_port"`
		Comment   string `json:"comment"`
		// ExitMode is the exit-segment forwarding mode (single hop or a
		// chain's last hop); empty keeps the current mode so clients that
		// don't send it can't silently reset a userspace exit back to kernel.
		// Mode is its legacy alias honored for single-node rules only — see
		// hopsForChain.
		Mode     string `json:"mode"`
		ExitMode string `json:"exit_mode"`
		Hops     []struct {
			NodeID int64  `json:"node_id"`
			Mode   string `json:"mode"`
		} `json:"hops"`
		// ViaNodeIDs is the ordered middle-layer path. A pointer tells "not
		// sent" (keep the stored path — old clients must not silently strip
		// layers) apart from an explicit empty list (clear the layers).
		ViaNodeIDs *[]int64 `json:"via_node_ids"`
		// EntryFamily selects the entry endpoint's IP family: "v4" (default),
		// "v6", or "both". Empty defaults to "v4".
		EntryFamily string `json:"entry_family"`
		// Via marks the request's origin surface ("topology-drag" when the
		// change came from a topology drag); it only lands in the audit
		// detail and never changes validation.
		Via string `json:"via"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	name := strings.TrimSpace(body.Name)
	proto := strings.ToLower(strings.TrimSpace(body.Proto))
	if name == "" || !validRuleProto(proto) {
		jsonErr(w, http.StatusBadRequest, "名称必填，协议须为 tcp、udp 或 tcp+udp")
		return
	}
	exitHost, exitPort, err := parseExit(body.Exit)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateExitTarget(exitHost, netguard.TierAdmin); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entryFamily, err := normalizeEntryFamily(body.EntryFamily)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Three ways to resolve the chain, in priority order:
	//   node_id / via_node_ids -> re-derive from the selected entry node and
	//               middle-layer path (single/composite); this is how the entry
	//               node or the via path gets switched. A sent via_node_ids
	//               field alone (even with node_id absent) re-derives so an
	//               explicit empty list can clear the layers.
	//   hops     -> explicit chain (reorder/mode edits).
	//   neither  -> keep the existing chain; RegenerateRule reuses each node's
	//               current listen port so a header-only edit doesn't churn the
	//               entry endpoint or installed ports.
	var hops []db.HopInput
	switch {
	case body.NodeID > 0 || body.ViaNodeIDs != nil:
		entryID := body.NodeID
		if entryID == 0 {
			entryID = rl.NodeID
		}
		vias := rl.ViaNodeIDs
		if body.ViaNodeIDs != nil {
			vias = *body.ViaNodeIDs
		}
		derived, composite, derr := s.hopsForChain(entryID, vias, body.Mode, body.ExitMode)
		if derr != nil {
			jsonErr(w, http.StatusBadRequest, derr.Error())
			return
		}
		hops = derived
		// A same-entry edit without an explicit exit-segment mode keeps the
		// exit hop's current mode, so clients that don't send one can't
		// silently reset a userspace exit back to kernel. Any chain beyond a
		// bare single node treats only exit_mode as explicit — the legacy mode
		// field never was an exit-segment request for them.
		explicit := body.ExitMode != "" || (!composite && body.Mode != "")
		if !explicit && entryID == rl.NodeID {
			if existing, _ := db.ListRuleHops(s.DB, id); len(existing) > 0 {
				hops[len(hops)-1].Mode = existing[len(existing)-1].Mode
			}
		}
		rl.NodeID = entryID
		rl.ViaNodeIDs = vias
	case len(body.Hops) == 0:
		existing, err := db.ListRuleHops(s.DB, id)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if len(existing) == 0 {
			jsonErr(w, http.StatusBadRequest, "至少添加一个节点")
			return
		}
		hops = make([]db.HopInput, len(existing))
		for i, h := range existing {
			hops[i] = db.HopInput{NodeID: h.NodeID, Mode: h.Mode, ViaNodeID: h.ViaNodeID}
		}
		// A header-only edit still owns the exit segment: an explicit
		// exit_mode (or the single-node legacy mode) applies to the last hop
		// instead of being silently dropped with a 200.
		if body.ExitMode != "" {
			hops[len(hops)-1].Mode = body.ExitMode
		} else if body.Mode != "" && len(hops) == 1 {
			hops[0].Mode = body.Mode
		}
	default:
		hops = make([]db.HopInput, len(body.Hops))
		for i, h := range body.Hops {
			hops[i] = db.HopInput{NodeID: h.NodeID, Mode: h.Mode, ViaNodeID: h.NodeID}
		}
	}
	if body.EntryPort > 0 && len(hops) > 0 {
		hops[0].DesiredPort = body.EntryPort
	}
	rl.Name, rl.Proto, rl.ExitHost, rl.ExitPort = name, proto, exitHost, exitPort
	rl.Comment = strings.TrimSpace(body.Comment)
	// Absent entry_family keeps the stored family — only an explicit value
	// changes it, mirroring how an empty mode keeps the exit segment.
	if entryFamily != "" {
		rl.EntryFamily = entryFamily
	}
	// OwnerID can be updated to reassign the rule to a different user (e.g.
	// for speed limit shaping which keys on the rule owner's grant).
	if body.OwnerID != nil {
		if *body.OwnerID > 0 {
			if _, err := db.GetUserByID(s.DB, *body.OwnerID); err != nil {
				jsonErr(w, http.StatusBadRequest, "指定的用户不存在")
				return
			}
			rl.OwnerID = sql.NullInt64{Int64: *body.OwnerID, Valid: true}
		} else {
			rl.OwnerID = sql.NullInt64{}
		}
	}
	tx, err := s.DB.Begin()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()
	if err := db.UpdateRuleHeader(tx, rl); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	entry, entryV6, affected, err := db.RegenerateRule(tx, rl, hops, nil)
	if err != nil {
		jsonRegenerateErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	auditDetail := name
	if body.Via == "topology-drag" {
		auditDetail = name + " · via=topology-drag"
	}
	db.WriteAudit(s.DB, u.ID, "rule.save", strconv.FormatInt(id, 10), auditDetail)
	s.apiDispatchFanout(affected)
	jsonOK(w, map[string]any{"ok": true, "entry": entry, "entry_v6": entryV6})
}

func (s *Server) apiToggleRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	rl, err := db.GetRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	s.toggleRule(w, u.ID, "rule.toggle", rl)
}

func (s *Server) apiDeleteRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	nodes, err := db.DeleteRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "rule.delete", strconv.FormatInt(id, 10), "")
	s.apiDispatchFanout(nodes)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiReallocateRuleHop(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	pos, _ := strconv.Atoi(chi.URLParam(r, "pos"))
	rl, err := db.GetRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	hops, err := db.ListRuleHops(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if pos < 0 || pos >= len(hops) {
		jsonErr(w, http.StatusBadRequest, "跳序号非法")
		return
	}
	var body struct {
		Port int `json:"port"`
	}
	_ = decodeJSON(r, &body)

	inputs := make([]db.HopInput, len(hops))
	for i, h := range hops {
		inputs[i] = db.HopInput{NodeID: h.NodeID, Mode: h.Mode, ViaNodeID: h.ViaNodeID}
	}
	var avoid map[int64]int
	if body.Port > 0 {
		inputs[pos].DesiredPort = body.Port
	} else {
		avoid = map[int64]int{hops[pos].NodeID: hops[pos].ListenPort}
	}
	tx, err := s.DB.Begin()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()
	_, _, affected, err := db.RegenerateRule(tx, rl, inputs, avoid)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "rule.reallocate", strconv.FormatInt(id, 10), strconv.Itoa(pos))
	s.apiDispatchFanout(affected)
	jsonOK(w, map[string]any{"ok": true})
}

// --- Users ---

func (s *Server) apiListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := db.ListUsers(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.FillUserRuleCounts(s.DB, users)
	if err := db.FillOpenUserRequests(s.DB, users); err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取用户申请失败: "+err.Error())
		return
	}
	jsonOK(w, map[string]any{"users": users})
}

func (s *Server) apiGetUser(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	target, err := db.GetUserByID(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	grantedNodes, grants, err := db.ListNodesForUser(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取用户授权失败: "+err.Error())
		return
	}
	allNodes, err := db.ListNodes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点失败: "+err.Error())
		return
	}
	rules, err := db.ListRulesByUser(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取用户规则失败: "+err.Error())
		return
	}
	if err := db.FillRuleTraffic(s.DB, rules); err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则流量失败: "+err.Error())
		return
	}
	ruleIDs := make([]int64, len(rules))
	for i, rl := range rules {
		ruleIDs[i] = rl.ID
	}
	hopsByRule, err := db.ListRuleHopsByRuleIDs(s.DB, ruleIDs)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则路径失败: "+err.Error())
		return
	}
	nodeByID := buildMap(allNodes, func(n *db.Node) int64 { return n.ID })
	// The landing_nodes preview doubles as a sync point: any successful
	// resolution keeps the materialized set fresh without waiting for the
	// background pass.
	landingPreview, lok := s.resolveLandingExits(target, false)
	if lok {
		s.syncLandingExits(target, landingPreview)
	}
	// Rebuild landing preview from DB present rows to include both source-synced
	// and repo-imported nodes. This is the authoritative materialized view.
	// Without this, repo-imported nodes (source='repo') disappear on page
	// refresh because resolveLandingExits only sees subscription/URI sources.
	dbIndex, indexErr := s.landingIndexFromDBChecked(id)
	if indexErr != nil {
		jsonErr(w, http.StatusInternalServerError, "读取落地节点失败: "+indexErr.Error())
		return
	}
	if dbIndex != nil {
		landingPreview = make([]landing.Node, 0, len(dbIndex))
		for _, n := range dbIndex {
			landingPreview = append(landingPreview, n)
		}
	} else if !lok {
		landingPreview = s.landingNodesFor(target, false)
	}
	// Build list items with relay_uri so the admin can copy the user's proxy link
	// without relying on the admin browser's local landing URIs.
	idx := dbIndex
	ruleViews := make([]ruleListItem, 0, len(rules))
	for _, rl := range rules {
		item := buildRuleListItemFromHops(rl, target.Username, hopsByRule[rl.ID], nodeByID)
		item.classifyExit(idx, true)
		ruleViews = append(ruleViews, item)
	}
	// Day buckets use Asia/Shanghai calendar days (北京时间 0–23:59).
	// Billable view is raw × billing_rate on the client.
	todayRaw, err := db.TodayUserTrafficBytes(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取今日流量失败: "+err.Error())
		return
	}
	yesterdayRaw, err := db.YesterdayUserTrafficBytes(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取昨日流量失败: "+err.Error())
		return
	}
	userRequests, err := db.ListUserRequests(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取用户申请失败: "+err.Error())
		return
	}
	jsonOK(w, map[string]any{
		"user": apiUserFullView(target), "nodes": grantedNodes,
		"grants": grants, "all_nodes": allNodes,
		"rules":               ruleViews,
		"landing_nodes":       landingPreview,
		"today_raw_bytes":     todayRaw,
		"today_day":           db.DayKeyNow(),
		"yesterday_raw_bytes": yesterdayRaw,
		"yesterday_day":       db.DayKeyYesterday(),
		"requests":            userRequests,
	})
}

func (s *Server) apiCreateUser(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		Username          string  `json:"username"`
		Password          string  `json:"password"`
		Role              string  `json:"role"`
		MaxForwards       int     `json:"max_forwards"`
		TrafficQuotaBytes int64   `json:"traffic_quota_bytes"`
		ExpiresAt         string  `json:"expires_at"`
		LandingSubURL     string  `json:"landing_sub_url"`
		AdminNote         string  `json:"admin_note"`
		BillingRate       float64 `json:"billing_rate"`
		GroupID           int64   `json:"group_id"`
		TrafficResetDays  int     `json:"traffic_reset_days"`
		TrafficResetDay   int     `json:"traffic_reset_day"`
		Unidirectional    bool    `json:"unidirectional"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	username := strings.TrimSpace(body.Username)
	if username == "" || body.Password == "" {
		jsonErr(w, http.StatusBadRequest, "用户名和密码不能为空")
		return
	}
	role := body.Role
	if role == "" {
		role = "user"
	}
	if role != "admin" && role != "user" {
		jsonErr(w, http.StatusBadRequest, "角色须为 admin 或 user")
		return
	}
	// Audit E4: an unparseable expiry used to be silently dropped
	// AFTER the user was created, leaving a never-expiring account
	// behind a 200 OK. Validate up front, like apiUpdateUserProfile.
	var expiresAt *int64
	if raw := strings.TrimSpace(body.ExpiresAt); raw != "" {
		et, err := db.ParseBusinessDateEnd(raw)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, "到期时间格式不正确（应为 YYYY-MM-DD）")
			return
		}
		expiresAt = &et
	}
	hash, err := HashPassword(body.Password)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	id, err := db.CreateUser(s.DB, username, hash, role)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			jsonErr(w, http.StatusBadRequest, "用户名已存在")
			return
		}
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	maxFwd := body.MaxForwards
	if maxFwd <= 0 {
		maxFwd = 100
	}
	billingRate := body.BillingRate
	if billingRate <= 0 {
		billingRate = 1
	}
	resetDays := body.TrafficResetDays
	if resetDays < 0 {
		resetDays = 0
	}
	resetDay := body.TrafficResetDay
	if resetDay < 0 || resetDay > 31 {
		resetDay = 0
	}
	uni := 0
	if body.Unidirectional {
		uni = 1
	}
	if _, err := s.DB.Exec(`UPDATE users SET max_forwards=?, traffic_quota_bytes=?, billing_rate_milli=?, traffic_reset_days=?, traffic_reset_day=?, unidirectional=? WHERE id=?`,
		maxFwd, body.TrafficQuotaBytes, db.RateMilli(billingRate), resetDays, resetDay, uni, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if expiresAt != nil {
		if _, err := s.DB.Exec(`UPDATE users SET expires_at=? WHERE id=?`, *expiresAt, id); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.LandingSubURL != "" || body.AdminNote != "" {
		if _, err := s.DB.Exec(`UPDATE users SET landing_sub_url=?, admin_note=? WHERE id=?`, strings.TrimSpace(body.LandingSubURL), strings.TrimSpace(body.AdminNote), id); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.GroupID > 0 {
		if err := db.SetUserFolder(s.DB, id, body.GroupID); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	db.WriteAudit(s.DB, u.ID, "user.create", strconv.FormatInt(id, 10), username)
	created, _ := db.GetUserByID(s.DB, id)
	jsonOK(w, map[string]any{"user": created})
}

func (s *Server) apiGrantNode(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	userID, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		NodeID            int64   `json:"node_id"`
		NodeIDs           []int64 `json:"node_ids"`
		MaxForwards       int     `json:"max_forwards"`
		TrafficQuotaBytes int64   `json:"traffic_quota_bytes"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.MaxForwards <= 0 {
		body.MaxForwards = defaultGrantMaxForwards
	}
	ids := body.NodeIDs
	if len(ids) == 0 && body.NodeID != 0 {
		ids = []int64{body.NodeID}
	}
	if len(ids) == 0 {
		jsonErr(w, http.StatusBadRequest, "请选择节点")
		return
	}
	for _, nid := range ids {
		n, err := db.GetNode(s.DB, nid)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, "节点不存在")
			return
		}
		if n.NodeType == "self" {
			jsonErr(w, http.StatusBadRequest, "本机节点不能授权给用户")
			return
		}
		if err := db.GrantNode(s.DB, userID, nid, body.MaxForwards, body.TrafficQuotaBytes); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		db.WriteAudit(s.DB, u.ID, "user.grant_node", strconv.FormatInt(userID, 10), strconv.FormatInt(nid, 10))
	}
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiRevokeNode(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	userID, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	nodeID, err := urlParamInt64(r, "nodeID")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad node id")
		return
	}
	if err := db.RevokeNode(s.DB, userID, nodeID); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Revoking access must also stop the user's existing forwarding on that node;
	// otherwise the rules keep running (and keep billing) with no grant behind
	// them. Delete them and re-push the affected nodes so the kernel converges.
	affected, err := db.DeleteRulesForUserNode(s.DB, userID, nodeID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.apiDispatchFanout(affected)
	db.WriteAudit(s.DB, u.ID, "user.revoke_node", strconv.FormatInt(userID, 10), strconv.FormatInt(nodeID, 10))
	jsonOK(w, map[string]any{"ok": true, "removed_rule_nodes": len(affected)})
}

func (s *Server) apiBatchRevokeNodes(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	userID, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		NodeIDs []int64 `json:"node_ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if len(body.NodeIDs) == 0 {
		jsonErr(w, http.StatusBadRequest, "请选择节点")
		return
	}
	var affected []int64
	for _, nid := range body.NodeIDs {
		if err := db.RevokeNode(s.DB, userID, nid); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		nodes, err := db.DeleteRulesForUserNode(s.DB, userID, nid)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		affected = append(affected, nodes...)
		db.WriteAudit(s.DB, u.ID, "user.revoke_node", strconv.FormatInt(userID, 10), strconv.FormatInt(nid, 10))
	}
	s.apiDispatchFanout(affected)
	jsonOK(w, map[string]any{"ok": true})
}

// execUpdateChecked runs an UPDATE and reports whether it matched a
// row (audit E5): several settings endpoints used to return
// {"ok":true} for a target that does not exist, because they never
// looked at RowsAffected.
func execUpdateChecked(d *sql.DB, query string, args ...any) (bool, error) {
	res, err := d.Exec(query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Server) apiSetUserQuota(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		TrafficQuotaBytes int64 `json:"traffic_quota_bytes"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.TrafficQuotaBytes < 0 {
		jsonErr(w, http.StatusBadRequest, "字节数无效")
		return
	}
	matched, err := execUpdateChecked(s.DB, `UPDATE users SET traffic_quota_bytes=? WHERE id=?`, body.TrafficQuotaBytes, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !matched {
		jsonErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	db.WriteAudit(s.DB, u.ID, "user.set_quota_bytes", strconv.FormatInt(id, 10), strconv.FormatInt(body.TrafficQuotaBytes, 10))
	// Re-evaluate immediately: an already-over-quota user must be cut off
	// without waiting for the next traffic sample batch.
	s.enforceUserQuota(id)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiSetMaxForwards(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		MaxForwards int `json:"max_forwards"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.MaxForwards < 0 {
		jsonErr(w, http.StatusBadRequest, "配额数无效")
		return
	}
	matched, err := execUpdateChecked(s.DB, `UPDATE users SET max_forwards=? WHERE id=?`, body.MaxForwards, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !matched {
		jsonErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	db.WriteAudit(s.DB, u.ID, "user.set_max_forwards", strconv.FormatInt(id, 10), strconv.Itoa(body.MaxForwards))
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiSetUserExpiry(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		ExpiresAt string `json:"expires_at"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	var expiresAt int64
	raw := strings.TrimSpace(body.ExpiresAt)
	if raw != "" {
		et, err := db.ParseBusinessDateEnd(raw)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, "日期格式无效（需 YYYY-MM-DD 或 YYYY-MM-DD HH:MM）")
			return
		}
		expiresAt = et
	}
	if _, err := s.DB.Exec(`UPDATE users SET expires_at=? WHERE id=?`, expiresAt, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "user.set_expiry", strconv.FormatInt(id, 10), raw)
	// Re-dispatch so expiry (or extension) takes effect immediately in the kernel.
	if nodes, err := db.DistinctUserNodes(s.DB, id); err == nil {
		for _, n := range nodes {
			if err := s.dispatchToNode(n); err != nil {
				log.Printf("expiry: re-dispatch node %d after setting user %d expiry: %v", n, id, err)
			}
		}
	}
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiResetUserTraffic(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if err := db.ResetAllUserTraffic(s.DB, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// If the user was disabled for exceeding quota, lift the ban so the
	// subsequent re-dispatch pushes their rules back to the kernel.
	if target, err := db.GetUserByID(s.DB, id); err == nil &&
		target.Disabled && target.DisableReason.Valid && target.DisableReason.String == "流量超额" {
		_ = db.SetUserDisabled(s.DB, id, false, "")
	}
	// re-dispatch rules on nodes that may have been excluded by per-node quota
	dispatchFailed := false
	if nodes, err := db.DistinctUserNodes(s.DB, id); err == nil {
		for _, n := range nodes {
			if err := s.dispatchToNode(n); err != nil {
				dispatchFailed = true
			}
		}
	}
	db.WriteAudit(s.DB, u.ID, "user.reset_traffic", strconv.FormatInt(id, 10), "")
	jsonOK(w, map[string]any{"ok": true, "dispatch_failed": dispatchFailed})
}

func (s *Server) apiUpdateUserProfile(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		ExpiresAt        string  `json:"expires_at"`
		MaxForwards      int     `json:"max_forwards"`
		TrafficQuotaGB   float64 `json:"traffic_quota_gb"`
		TrafficResetDays int     `json:"traffic_reset_days"`
		TrafficResetDay  int     `json:"traffic_reset_day"`
		AdminNote        string  `json:"admin_note"`
		BillingRate      float64 `json:"billing_rate"`
		Unidirectional   *bool   `json:"unidirectional"`
	}

	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.MaxForwards < 0 {
		jsonErr(w, http.StatusBadRequest, "配额数无效")
		return
	}
	if body.TrafficQuotaGB < 0 {
		jsonErr(w, http.StatusBadRequest, "流量配额无效")
		return
	}
	if body.TrafficResetDays < 0 {
		jsonErr(w, http.StatusBadRequest, "天数无效")
		return
	}
	if body.TrafficResetDay < 0 || body.TrafficResetDay > 31 {
		jsonErr(w, http.StatusBadRequest, "清零日无效")
		return
	}

	var expiresAt int64
	raw := strings.TrimSpace(body.ExpiresAt)
	if raw != "" {
		et, err := db.ParseBusinessDateEnd(raw)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, "日期格式无效（需 YYYY-MM-DD 或 YYYY-MM-DD HH:MM）")
			return
		}
		expiresAt = et
	}

	// Audit E6: cap before converting. 1e6 GB (~1 EB) and a 1000x
	// rate are far beyond any real plan; beyond the caps the old
	// code's float->int64 overflow wrapped to a negative value that
	// was then "clamped" to 0 — which this column reads as
	// UNLIMITED. Refuse instead.
	if body.TrafficQuotaGB > 1_000_000 {
		jsonErr(w, http.StatusBadRequest, "流量配额过大")
		return
	}
	trafficQuotaBytes := int64(body.TrafficQuotaGB * 1073741824)
	if trafficQuotaBytes < 0 {
		jsonErr(w, http.StatusBadRequest, "流量配额无效")
		return
	}

	billingRate := body.BillingRate
	if billingRate <= 0 {
		billingRate = 1.0
	}
	if billingRate > 1000 {
		jsonErr(w, http.StatusBadRequest, "计费倍率过大（上限 1000）")
		return
	}
	q := `UPDATE users SET expires_at=?, max_forwards=?, traffic_quota_bytes=?, traffic_reset_days=?, traffic_reset_day=?, admin_note=?, billing_rate_milli=?`
	args := []any{expiresAt, body.MaxForwards, trafficQuotaBytes, body.TrafficResetDays, body.TrafficResetDay, strings.TrimSpace(body.AdminNote), db.RateMilli(billingRate)}
	auditExtra := ""
	if body.Unidirectional != nil {
		v := 0
		auditExtra = "双向"
		if *body.Unidirectional {
			v = 1
			auditExtra = "单向"
		}
		q += `, unidirectional=?`
		args = append(args, v)
	}
	q += ` WHERE id=?`
	args = append(args, id)
	matched, err := execUpdateChecked(s.DB, q, args...)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !matched {
		jsonErr(w, http.StatusNotFound, "用户不存在")
		return
	}

	db.WriteAudit(s.DB, u.ID, "user.update_profile", strconv.FormatInt(id, 10), auditExtra)
	// Profile may lower the quota or raise billing_rate so an existing used
	// counter now exceeds the cap — enforce before the fan-out so the next
	// push already excludes a freshly disabled owner.
	s.enforceUserQuota(id)
	dispatchFailed := false
	if nodes, err := db.DistinctUserNodes(s.DB, id); err == nil {
		for _, n := range nodes {
			if err := s.dispatchToNode(n); err != nil {
				dispatchFailed = true
			}
		}
	}
	jsonOK(w, map[string]any{"ok": true, "dispatch_failed": dispatchFailed})
}

func (s *Server) apiToggleUser(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	target, err := db.GetUserByID(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if target.ID == u.ID {
		jsonErr(w, http.StatusBadRequest, "不能禁用自己")
		return
	}
	willDisable := !target.Disabled
	reason := ""
	if willDisable {
		reason = "管理员手动禁用"
	}
	if err := db.SetUserDisabled(s.DB, id, willDisable, reason); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if willDisable {
		// Audit C8: kill live sessions too. Disabling alone left the
		// sessions table untouched, so re-enabling resurrected any
		// session issued before the ban (possibly the very device
		// that caused it). The password-reset path already deletes
		// sessions; disabling now matches it.
		if _, err := s.DB.Exec(`DELETE FROM sessions WHERE user_id=?`, id); err != nil {
			log.Printf("apiToggleUser: delete sessions for user %d: %v", id, err)
		}
	}
	// Re-dispatch either way: disabling drops this user's rules from the
	// affected nodes, enabling restores them.
	if nodes, err := db.DistinctUserNodes(s.DB, id); err == nil {
		s.apiDispatchFanout(nodes)
	}
	db.WriteAudit(s.DB, u.ID, "user.toggle", strconv.FormatInt(id, 10), fmt.Sprintf("disabled=%v", willDisable))
	jsonOK(w, map[string]any{"ok": true, "disabled": willDisable})
}

func (s *Server) apiResetUserPassword(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	target, err := db.GetUserByID(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if target.Role == "admin" {
		jsonErr(w, http.StatusForbidden, "不支持重置管理员密码")
		return
	}
	newPw := db.RandToken(8)
	hash, err := HashPassword(newPw)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := s.DB.Exec(`UPDATE users SET pw_hash=? WHERE id=?`, hash, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, _ = s.DB.Exec(`DELETE FROM sessions WHERE user_id=?`, id)
	db.WriteAudit(s.DB, u.ID, "user.reset_password", strconv.FormatInt(id, 10), "")
	jsonOK(w, map[string]any{"ok": true, "new_password": newPw})
}

func (s *Server) apiDeleteUser(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if id == u.ID {
		jsonErr(w, http.StatusBadRequest, "不能删除自己")
		return
	}
	target, err := db.GetUserByID(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if target.Role == "admin" {
		jsonErr(w, http.StatusForbidden, "不支持删除管理员")
		return
	}
	affected, err := db.DeleteRulesForUser(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := db.DeleteUser(s.DB, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.apiDispatchFanout(affected)
	db.WriteAudit(s.DB, u.ID, "user.delete", strconv.FormatInt(id, 10), "")
	jsonOK(w, map[string]any{"ok": true})
}

// --- My (user self-service) endpoints ---

func (s *Server) apiMyDashboard(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	grantedNodes, grants, err := db.ListNodesForUser(s.DB, u.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点授权失败: "+err.Error())
		return
	}
	rules, err := db.ListRulesByUser(s.DB, u.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取用户规则失败: "+err.Error())
		return
	}
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点失败: "+err.Error())
		return
	}
	// A composite's online state is derived from its children, which may not be
	// in the user's granted set — resolve over the full node list, then project
	// the result onto the granted nodes so the dashboard shows accurate status.
	s.reconcileNodeOnline(nodes)
	db.ResolveCompositeOnline(s.DB, nodes)
	onlineByID := make(map[int64]int, len(nodes))
	for _, n := range nodes {
		onlineByID[n.ID] = n.Online
	}
	for _, gn := range grantedNodes {
		if o, ok := onlineByID[gn.ID]; ok {
			gn.Online = o
		}
	}
	showRate, _ := db.GetSetting(s.DB, "show_rate_to_user")
	userView := apiUserSelfView(u)
	// Same fix as apiMe: ensure has_landing_source is true for users with
	// repo-imported exits so the sidebar stays consistent on the dashboard.
	if !userView["has_landing_source"].(bool) {
		if exits, _ := db.PresentLandingExitsForUser(s.DB, u.ID); len(exits) > 0 {
			userView["has_landing_source"] = true
		}
	}
	// Present landing exits with expires_at for the user overview "还剩 X 天" banner.
	landingExits := []map[string]any{}
	if exits, err := db.PresentLandingExitsForUser(s.DB, u.ID); err == nil {
		for _, e := range exits {
			if e.ExpiresAt <= 0 {
				continue
			}
			name := e.Name
			if e.NameOverride != "" {
				name = e.NameOverride
			}
			landingExits = append(landingExits, map[string]any{
				"host": e.Host, "port": e.Port, "name": name, "expires_at": e.ExpiresAt,
			})
		}
	}
	jsonOK(w, map[string]any{
		"user": userView, "nodes": grantedNodes, "grants": grants,
		"rules": rules, "show_rate": showRate == "1",
		"landing_exits": landingExits,
	})
}

func (s *Server) apiMyListRules(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	rules, err := db.ListRulesByUser(s.DB, u.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取用户规则失败: "+err.Error())
		return
	}
	if err := db.FillRuleTraffic(s.DB, rules); err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则流量失败: "+err.Error())
		return
	}
	idx := s.landingIndexFromDB(u.ID)
	grantedNodes, _, err := db.ListNodesForUser(s.DB, u.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点授权失败: "+err.Error())
		return
	}
	grantedByID := buildMap(grantedNodes, func(n *db.Node) int64 { return n.ID })
	br := u.BillingRate
	if br <= 0 {
		br = 1
	}
	views := make([]ruleListItem, 0, len(rules))
	ruleIDs := make([]int64, len(rules))
	for i, rl := range rules {
		ruleIDs[i] = rl.ID
	}
	hopsByRule, err := db.ListRuleHopsByRuleIDs(s.DB, ruleIDs)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则路径失败: "+err.Error())
		return
	}
	// Physical hop nodes may sit outside the grant. Load those, plus the
	// direct children of granted composites, and copy relay/Hops onto the
	// granted pointers. The response still sends only granted nodes.
	extraNodes := make([]int64, 0)
	seenHopNode := map[int64]bool{}
	for _, hs := range hopsByRule {
		for _, h := range hs {
			if h != nil && !seenHopNode[h.NodeID] {
				seenHopNode[h.NodeID] = true
				extraNodes = append(extraNodes, h.NodeID)
			}
		}
	}
	allByID, err := db.AttachCompositeStructure(s.DB, grantedNodes, extraNodes)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点失败: "+err.Error())
		return
	}
	for _, rl := range rules {
		item := buildRuleListItemFromHops(rl, "", hopsByRule[rl.ID], allByID)
		item.classifyExit(idx, true)
		if n := grantedByID[rl.NodeID]; n != nil {
			item.RateMultiplier = n.RateMultiplier
		} else {
			item.RateMultiplier = 1
		}
		item.BillingRate = br
		views = append(views, item)
	}
	s.fillRuleChains(views, allByID)
	s.fillLineGroupBadges(views)
	grantedIDs := make([]int64, 0, len(grantedNodes))
	for _, n := range grantedNodes {
		grantedIDs = append(grantedIDs, n.ID)
	}
	edges, _ := db.ListNodeBindingsAmong(s.DB, grantedIDs)
	showRate, _ := db.GetSetting(s.DB, "show_rate_to_user")
	jsonOK(w, map[string]any{
		"rules": views, "nodes": grantedNodes,
		"node_by_id": grantedByID, "show_rate": showRate == "1",
		"bindings": edges,
	})
}

func (s *Server) apiMyGetRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	rl, err := db.GetRule(s.DB, id)
	if err != nil || !rl.OwnerID.Valid || rl.OwnerID.Int64 != u.ID {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err := db.FillRuleTraffic(s.DB, []*db.Rule{rl}); err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则流量失败: "+err.Error())
		return
	}
	hops, err := db.ListRuleHops(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取规则路径失败: "+err.Error())
		return
	}
	grantedNodes, _, err := db.ListNodesForUser(s.DB, u.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点授权失败: "+err.Error())
		return
	}
	extraNodes := make([]int64, 0, len(hops))
	seenHopNode := map[int64]bool{}
	for _, h := range hops {
		if h != nil && !seenHopNode[h.NodeID] {
			seenHopNode[h.NodeID] = true
			extraNodes = append(extraNodes, h.NodeID)
		}
	}
	allByID, err := db.AttachCompositeStructure(s.DB, grantedNodes, extraNodes)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取节点失败: "+err.Error())
		return
	}
	grantedByID := buildMap(grantedNodes, func(n *db.Node) int64 { return n.ID })
	idx, err := s.landingIndexFromDBChecked(u.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取落地节点失败: "+err.Error())
		return
	}
	item := buildRuleListItemFromHops(rl, "", hops, allByID)
	item.classifyExit(idx, true)
	if n := grantedByID[rl.NodeID]; n != nil {
		item.RateMultiplier = n.RateMultiplier
	} else {
		item.RateMultiplier = 1
	}
	item.BillingRate = u.BillingRate
	if item.BillingRate <= 0 {
		item.BillingRate = 1
	}
	views := []ruleListItem{item}
	s.fillRuleChains(views, allByID)
	s.fillLineGroupBadges(views)
	item = views[0]
	showRate, err := db.GetSetting(s.DB, "show_rate_to_user")
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取用户设置失败: "+err.Error())
		return
	}
	jsonOK(w, map[string]any{
		"rule": item, "nodes": grantedNodes, "node_by_id": grantedByID,
		"show_rate": showRate == "1",
	})
}

func (s *Server) apiMyCreateRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	if u.Disabled {
		jsonErr(w, http.StatusForbidden, "用户已被禁用")
		return
	}
	if u.ExpiresAt.Valid && u.ExpiresAt.Int64 > 0 && u.ExpiresAt.Int64 < time.Now().Unix() {
		jsonErr(w, http.StatusForbidden, "用户已过期")
		return
	}
	var body struct {
		NodeID    int64  `json:"node_id"`
		Name      string `json:"name"`
		Proto     string `json:"proto"`
		Exit      string `json:"exit"`
		EntryPort int    `json:"entry_port"`
		Comment   string `json:"comment"`
		// ExitMode is the exit-segment forwarding mode: the only hop of a
		// single-node rule, or the last hop of a composite chain (whose
		// inter-node hops take their modes from the node config). Mode is its
		// legacy alias honored for single-node rules only — see hopsForChain.
		Mode     string `json:"mode"`
		ExitMode string `json:"exit_mode"`
		// ViaNodeIDs is the ordered middle-layer path. A pointer tells "not
		// sent" apart from an explicit empty list; each via is authorized on
		// its own grant just like the entry node.
		ViaNodeIDs *[]int64 `json:"via_node_ids"`
		// EntryFamily selects the entry endpoint's IP family: "v4" (default),
		// "v6", or "both". Empty defaults to "v4".
		EntryFamily string `json:"entry_family"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	name := strings.TrimSpace(body.Name)
	proto := strings.ToLower(strings.TrimSpace(body.Proto))
	if name == "" || !validRuleProto(proto) {
		jsonErr(w, http.StatusBadRequest, "名称必填，协议须为 tcp、udp 或 tcp+udp")
		return
	}
	exitHost, exitPort, err := parseExit(body.Exit)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateExitTarget(exitHost, netguard.TierUser); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entryFamily, err := normalizeEntryFamily(body.EntryFamily)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.NodeID == 0 {
		jsonErr(w, http.StatusBadRequest, "node_id 不能为空")
		return
	}

	// The grant on the selected node both authorizes the request and carries
	// the per-node forward cap. A composite node is the unit of authorization:
	// granting it authorizes the whole chain, so the check is on the composite
	// itself, not its sub-nodes.
	grant, gerr := db.GetNodeGrant(s.DB, u.ID, body.NodeID)
	if gerr != nil {
		jsonErr(w, http.StatusForbidden, "无权使用该节点")
		return
	}

	// Each middle-layer node is authorized on its own grant before the chain
	// is validated, so a revoked via is rejected as forbidden rather than
	// falling through to the role/binding checks.
	vias := viasOf(body.ViaNodeIDs)
	for _, viaID := range vias {
		if _, gerr := db.GetNodeGrant(s.DB, u.ID, viaID); gerr != nil {
			jsonErr(w, http.StatusForbidden, "无权使用中间层节点")
			return
		}
	}

	hops, _, derr := s.hopsForChain(body.NodeID, vias, body.Mode, body.ExitMode)
	if derr != nil {
		jsonErr(w, http.StatusBadRequest, derr.Error())
		return
	}

	if body.EntryPort > 0 {
		hops[0].DesiredPort = body.EntryPort
	}

	// Quota counts and the insert run inside one BEGIN IMMEDIATE
	// transaction (audit C1): counting outside the transaction let
	// concurrent creators all pass the same pre-limit count and
	// overshoot the cap.
	rl := &db.Rule{
		NodeID:      body.NodeID,
		OwnerID:     nullInt64(u.ID),
		Name:        name,
		Proto:       proto,
		ExitHost:    exitHost,
		ExitPort:    exitPort,
		Comment:     strings.TrimSpace(body.Comment),
		EntryFamily: entryFamily,
		ViaNodeIDs:  vias,
	}
	var id int64
	var entry, entryV6 string
	var affected []int64
	var regenErr error
	txErr := db.RunImmediateTx(r.Context(), s.DB, func(tx db.DBTX) error {
		// Per-node cap: counted by rule, so a composite rule counts once
		// against the composite node's grant.
		if cnt, _ := db.CountRulesForUserNode(tx, u.ID, body.NodeID); cnt+1 > grant.MaxForwards {
			return &quotaError{msg: fmt.Sprintf("超出该节点的转发上限（%d）", grant.MaxForwards)}
		}
		// Global per-user quota.
		if err := s.checkUserRuleQuota(tx, u, len(hops), 0); err != nil {
			return err
		}
		var err error
		id, err = db.CreateRule(tx, rl)
		if err != nil {
			return err
		}
		rl.ID = id
		entry, entryV6, affected, err = db.RegenerateRule(tx, rl, hops, nil)
		if err != nil {
			regenErr = err
			return err
		}
		return nil
	})
	if regenErr != nil {
		jsonRegenerateErr(w, regenErr)
		return
	}
	if txErr != nil {
		var qe *quotaError
		if errors.As(txErr, &qe) {
			jsonErr(w, http.StatusConflict, qe.msg)
			return
		}
		jsonErr(w, http.StatusInternalServerError, txErr.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "rule.user_create", strconv.FormatInt(id, 10), name)
	s.apiDispatchFanout(affected)
	jsonOK(w, map[string]any{"ok": true, "rule_id": id, "entry": entry, "entry_v6": entryV6})
}

// apiMyUpdateRule lets a user edit their own rule: name / proto / exit / comment
// and the entry node. Switching the node re-derives the chain (single -> one
// hop, composite -> sub-hops) and is gated by the grant on the target node and
// the same caps create enforces; keeping the node reuses the existing chain so
// the entry endpoint doesn't churn on a header-only edit.
func (s *Server) apiMyUpdateRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	if u.Disabled {
		jsonErr(w, http.StatusForbidden, "用户已被禁用")
		return
	}
	if u.ExpiresAt.Valid && u.ExpiresAt.Int64 > 0 && u.ExpiresAt.Int64 < time.Now().Unix() {
		jsonErr(w, http.StatusForbidden, "用户已过期")
		return
	}
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	rl, err := db.GetRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if !rl.OwnerID.Valid || rl.OwnerID.Int64 != u.ID {
		jsonErr(w, http.StatusForbidden, "无权操作该规则")
		return
	}
	var body struct {
		NodeID    int64  `json:"node_id"`
		Name      string `json:"name"`
		Proto     string `json:"proto"`
		Exit      string `json:"exit"`
		EntryPort int    `json:"entry_port"`
		Comment   string `json:"comment"`
		// ExitMode is the exit-segment forwarding mode (single hop or a
		// chain's last hop); empty keeps the current mode so clients that
		// don't send it can't silently reset a userspace exit back to kernel.
		// Mode is its legacy alias honored for single-node rules only — see
		// hopsForChain.
		Mode     string `json:"mode"`
		ExitMode string `json:"exit_mode"`
		// ViaNodeIDs is the ordered middle-layer path. A pointer tells "not
		// sent" (keep the stored path — old clients must not silently strip
		// layers) apart from an explicit empty list (clear the layers).
		ViaNodeIDs *[]int64 `json:"via_node_ids"`
		// EntryFamily selects the entry endpoint's IP family: "v4" (default),
		// "v6", or "both". Empty defaults to "v4".
		EntryFamily string `json:"entry_family"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	name := strings.TrimSpace(body.Name)
	proto := strings.ToLower(strings.TrimSpace(body.Proto))
	if name == "" || !validRuleProto(proto) {
		jsonErr(w, http.StatusBadRequest, "名称必填，协议须为 tcp、udp 或 tcp+udp")
		return
	}
	exitHost, exitPort, err := parseExit(body.Exit)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateExitTarget(exitHost, netguard.TierUser); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entryFamily, err := normalizeEntryFamily(body.EntryFamily)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entryID := rl.NodeID
	if body.NodeID > 0 {
		entryID = body.NodeID
	}
	// Absent via_node_ids keeps the stored path so a header-only edit can't
	// silently strip the middle layers; an explicit list (empty included)
	// replaces it.
	vias := rl.ViaNodeIDs
	if body.ViaNodeIDs != nil {
		vias = *body.ViaNodeIDs
	}
	// The grant on the target node authorizes the rule and carries the per-node
	// cap; a composite is the unit of authorization (granting it covers the
	// whole chain), so the check is on the selected node itself.
	grant, gerr := db.GetNodeGrant(s.DB, u.ID, entryID)
	if gerr != nil {
		jsonErr(w, http.StatusForbidden, "无权使用该节点")
		return
	}
	// Each middle-layer node is authorized on its own grant before the chain
	// is validated, so a revoked via is rejected as forbidden rather than
	// falling through to the role/binding checks.
	for _, viaID := range vias {
		if _, gerr := db.GetNodeGrant(s.DB, u.ID, viaID); gerr != nil {
			jsonErr(w, http.StatusForbidden, "无权使用中间层节点")
			return
		}
	}
	hops, composite, derr := s.hopsForChain(entryID, vias, body.Mode, body.ExitMode)
	if derr != nil {
		jsonErr(w, http.StatusBadRequest, derr.Error())
		return
	}
	// Same-entry edits without an explicit exit-segment mode keep the exit
	// hop's current mode (see the admin update handler for the rationale).
	explicit := body.ExitMode != "" || (!composite && body.Mode != "")
	if !explicit && entryID == rl.NodeID {
		if existing, _ := db.ListRuleHops(s.DB, id); len(existing) > 0 {
			hops[len(hops)-1].Mode = existing[len(existing)-1].Mode
		}
	}
	if body.EntryPort > 0 && len(hops) > 0 {
		hops[0].DesiredPort = body.EntryPort
	}
	oldHops, err := db.ListRuleHops(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	oldNodeID := rl.NodeID
	rl.NodeID = entryID
	rl.ViaNodeIDs = vias
	rl.Name, rl.Proto, rl.ExitHost, rl.ExitPort = name, proto, exitHost, exitPort
	rl.Comment = strings.TrimSpace(body.Comment)
	// Absent entry_family keeps the stored family — only an explicit value
	// changes it, mirroring how an empty mode keeps the exit segment.
	if entryFamily != "" {
		rl.EntryFamily = entryFamily
	}
	// Quota counts and the update run inside one BEGIN IMMEDIATE
	// transaction (audit C1), same as create.
	var entry, entryV6 string
	var affected []int64
	var regenErr error
	txErr := db.RunImmediateTx(r.Context(), s.DB, func(tx db.DBTX) error {
		// Per-node cap only when moving to a different node — the rule
		// already counts against its current node, so a same-node edit
		// can't exceed it.
		if entryID != oldNodeID {
			if cnt, _ := db.CountRulesForUserNode(tx, u.ID, entryID); cnt+1 > grant.MaxForwards {
				return &quotaError{msg: fmt.Sprintf("超出该节点的转发上限（%d）", grant.MaxForwards)}
			}
		}
		// Global per-user quota, adjusted for this rule's existing hop count.
		if err := s.checkUserRuleQuota(tx, u, len(hops), len(oldHops)); err != nil {
			return err
		}
		if err := db.UpdateRuleHeader(tx, rl); err != nil {
			return err
		}
		var err error
		entry, entryV6, affected, err = db.RegenerateRule(tx, rl, hops, nil)
		if err != nil {
			regenErr = err
			return err
		}
		return nil
	})
	if regenErr != nil {
		jsonRegenerateErr(w, regenErr)
		return
	}
	if txErr != nil {
		var qe *quotaError
		if errors.As(txErr, &qe) {
			jsonErr(w, http.StatusConflict, qe.msg)
			return
		}
		jsonErr(w, http.StatusInternalServerError, txErr.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "rule.user_save", strconv.FormatInt(id, 10), name)
	s.apiDispatchFanout(affected)
	jsonOK(w, map[string]any{"ok": true, "entry": entry, "entry_v6": entryV6})
}

func (s *Server) apiMyToggleRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	rl, err := db.GetRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if !rl.OwnerID.Valid || rl.OwnerID.Int64 != u.ID {
		jsonErr(w, http.StatusForbidden, "无权操作该规则")
		return
	}
	if rl.Disabled {
		if u.Disabled {
			jsonErr(w, http.StatusForbidden, "用户已被禁用")
			return
		}
		if u.ExpiresAt.Valid && u.ExpiresAt.Int64 > 0 && u.ExpiresAt.Int64 < time.Now().Unix() {
			jsonErr(w, http.StatusForbidden, "用户已过期")
			return
		}
	}
	s.toggleRule(w, u.ID, "rule.user_toggle", rl)
}

func (s *Server) toggleRule(w http.ResponseWriter, actorID int64, auditAction string, rl *db.Rule) {
	willDisable := !rl.Disabled
	if err := db.SetRuleDisabled(s.DB, rl.ID, willDisable); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	nodes, err := db.RuleHopNodeIDs(s.DB, rl.ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	label := "off"
	if !willDisable {
		label = "on"
	}
	db.WriteAudit(s.DB, actorID, auditAction, strconv.FormatInt(rl.ID, 10), label)
	s.apiDispatchFanout(nodes)
	jsonOK(w, map[string]any{"ok": true, "disabled": willDisable})
}

func (s *Server) apiMyDeleteRule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	rl, err := db.GetRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if !rl.OwnerID.Valid || rl.OwnerID.Int64 != u.ID {
		jsonErr(w, http.StatusForbidden, "无权操作该规则")
		return
	}
	nodes, err := db.DeleteRule(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "rule.user_delete", strconv.FormatInt(id, 10), "")
	s.apiDispatchFanout(nodes)
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiSetAdminNote(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		AdminNote string `json:"admin_note"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if _, err := s.DB.Exec(`UPDATE users SET admin_note=? WHERE id=?`, strings.TrimSpace(body.AdminNote), id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, u.ID, "user.set_admin_note", strconv.FormatInt(id, 10), "")
	jsonOK(w, map[string]any{"ok": true})
}

// apiSetUserGroup moves a user into a folder. Prefer group_id; group_name is
// accepted for legacy clients (creates the folder if needed). group_id=0 or
// empty group_name ungroups.
func (s *Server) apiSetUserGroup(w http.ResponseWriter, r *http.Request) {
	actor := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		GroupID   *int64 `json:"group_id"`
		GroupName string `json:"group_name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	var folderID int64
	if body.GroupID != nil {
		folderID = *body.GroupID
		if err := db.SetUserFolder(s.DB, id, folderID); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		if err := db.SetUserGroupName(s.DB, id, strings.TrimSpace(body.GroupName)); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	db.WriteAudit(s.DB, actor.ID, "user.set_group", strconv.FormatInt(id, 10), strconv.FormatInt(folderID, 10))
	jsonOK(w, map[string]any{"ok": true})
}

// apiBatchSetUserGroup moves many users into a folder (group_id preferred).
func (s *Server) apiBatchSetUserGroup(w http.ResponseWriter, r *http.Request) {
	actor := userFromCtx(r.Context())
	var body struct {
		IDs       []int64 `json:"ids"`
		GroupID   *int64  `json:"group_id"`
		GroupName string  `json:"group_name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if len(body.IDs) == 0 {
		jsonErr(w, http.StatusBadRequest, "no users selected")
		return
	}
	if body.GroupID != nil {
		if err := db.SetUsersFolderBatch(s.DB, body.IDs, *body.GroupID); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
	} else if err := db.SetUserGroupNamesBatch(s.DB, body.IDs, strings.TrimSpace(body.GroupName)); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	db.WriteAudit(s.DB, actor.ID, "user.batch_set_group", strconv.Itoa(len(body.IDs)), "")
	jsonOK(w, map[string]any{"ok": true, "count": len(body.IDs)})
}

// --- User folders ---

func (s *Server) apiListUserFolders(w http.ResponseWriter, r *http.Request) {
	list, err := db.ListUserFolders(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if list == nil {
		list = []*db.Folder{}
	}
	var ungrouped int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM users WHERE group_id=0`).Scan(&ungrouped)
	jsonOK(w, map[string]any{"folders": list, "ungrouped": ungrouped})
}

func (s *Server) apiCreateUserFolder(w http.ResponseWriter, r *http.Request) {
	actor := userFromCtx(r.Context())
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	f, err := db.CreateUserFolder(s.DB, body.Name)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	db.WriteAudit(s.DB, actor.ID, "user_folder.create", strconv.FormatInt(f.ID, 10), f.Name)
	jsonOK(w, f)
}

func (s *Server) apiRenameUserFolder(w http.ResponseWriter, r *http.Request) {
	actor := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if err := db.RenameUserFolder(s.DB, id, body.Name); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	db.WriteAudit(s.DB, actor.ID, "user_folder.rename", strconv.FormatInt(id, 10), strings.TrimSpace(body.Name))
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiDeleteUserFolder(w http.ResponseWriter, r *http.Request) {
	actor := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if err := db.DeleteUserFolder(s.DB, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	db.WriteAudit(s.DB, actor.ID, "user_folder.delete", strconv.FormatInt(id, 10), "")
	jsonOK(w, map[string]any{"ok": true})
}

// --- Helpers ---

// withUser injects *db.User into ctx (same key as requireAuth).
func withUser(ctx context.Context, u *db.User) context.Context {
	return context.WithValue(ctx, userKey, u)
}

// apiUserView returns the minimal user representation for login response.
func apiUserView(u *db.User) map[string]any {
	return map[string]any{
		"id": u.ID, "username": u.Username, "role": u.Role,
	}
}

// apiUserFullView includes quota/traffic/expiry fields for /api/me and admin detail.
// apiUserSelfView is apiUserFullView for the user's own endpoints
// (/api/me and the user dashboard): the admin-only internal note
// must not be readable by its subject (audit B4).
func apiUserSelfView(u *db.User) map[string]any {
	m := apiUserFullView(u)
	delete(m, "admin_note")
	return m
}

func apiUserFullView(u *db.User) map[string]any {
	m := apiUserView(u)
	m["disabled"] = u.Disabled
	m["max_forwards"] = u.MaxForwards
	m["traffic_quota_bytes"] = u.TrafficQuotaBytes
	m["traffic_used_bytes"] = u.CycleBilled
	m["total_traffic_used_bytes"] = u.TotalBilled
	m["cycle_billed"] = u.CycleBilled
	m["total_billed"] = u.TotalBilled
	m["unidirectional"] = u.Unidirectional
	m["traffic_up_bytes"] = u.TrafficUpBytes
	m["traffic_down_bytes"] = u.TrafficDownBytes
	m["total_traffic_up_bytes"] = u.TotalTrafficUpBytes
	m["total_traffic_down_bytes"] = u.TotalTrafficDownBytes
	if u.ExpiresAt.Valid && u.ExpiresAt.Int64 != 0 {
		m["expires_at"] = u.ExpiresAt.Int64
	} else {
		m["expires_at"] = nil
	}
	if u.DisableReason.Valid {
		m["disable_reason"] = u.DisableReason.String
	} else {
		m["disable_reason"] = nil
	}
	m["landing_sub_url"] = u.LandingSubURL
	m["landing_uris"] = u.LandingURIs
	// Lets the user-side nav decide whether to show the landing-nodes entry
	// without an extra round-trip.
	m["has_landing_source"] = hasLandingSource(u)
	m["traffic_reset_days"] = u.TrafficResetDays
	m["traffic_reset_day"] = u.TrafficResetDay
	m["last_traffic_reset_at"] = u.LastTrafficResetAt
	m["admin_note"] = u.AdminNote
	m["billing_rate"] = u.BillingRate
	m["speed_limit_mbytes"] = u.SpeedLimitMBytes
	m["group_name"] = u.GroupName
	m["group_id"] = u.GroupID
	return m
}

// apiRewireRules regenerates affected rules and dispatches.
func (s *Server) apiRewireRules(ruleIDs []int64) {
	seen := map[int64]bool{}
	var affected []int64
	for _, rid := range ruleIDs {
		aff, err := s.regenerateRuleByID(rid)
		if err != nil {
			log.Printf("api rewire rule %d: %v", rid, err)
			continue
		}
		for _, n := range aff {
			if !seen[n] {
				seen[n] = true
				affected = append(affected, n)
			}
		}
	}
	s.apiDispatchFanout(affected)
}

// toInt64 converts various JSON number representations to int64.
func toInt64(v any) (int64, error) {
	switch n := v.(type) {
	case float64:
		return int64(n), nil
	case json.Number:
		return n.Int64()
	case string:
		return strconv.ParseInt(n, 10, 64)
	case int64:
		return n, nil
	default:
		return 0, fmt.Errorf("cannot convert %T to int64", v)
	}
}

// isValidRelayHost checks that a string is a valid IPv4 literal or hostname.
// relay_host (the data-plane v4 address) and relay_host_v6 are family-typed
// fields; an IPv6 literal here would look identical to a v4-only node's
// address to anything reading relay_host without also checking family,
// silently reintroducing the mixed-family bug this field split was meant to
// fix. IPv6 belongs exclusively in relay_host_v6.
func isValidRelayHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.To4() != nil
	}
	return resolver.IsHostname(host)
}

// isValidRelayHostV6 checks that a string is a valid IPv6 literal (not a
// v4-mapped one, which belongs in relay_host instead).
func isValidRelayHostV6(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() == nil
}

func (s *Server) apiSetPerNodeMaxForwards(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	userID, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	nodeID, err := urlParamInt64(r, "nodeID")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad node id")
		return
	}
	var body struct {
		MaxForwards int `json:"max_forwards"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.MaxForwards < 1 {
		jsonErr(w, http.StatusBadRequest, "规则数上限至少为 1")
		return
	}
	matched, err := execUpdateChecked(s.DB, `UPDATE user_nodes SET max_forwards=? WHERE user_id=? AND node_id=?`,
		body.MaxForwards, userID, nodeID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !matched {
		jsonErr(w, http.StatusNotFound, "该用户没有这个节点的授权记录")
		return
	}
	db.WriteAudit(s.DB, u.ID, "user.set_node_max_forwards", strconv.FormatInt(userID, 10),
		fmt.Sprintf("node=%d max=%d", nodeID, body.MaxForwards))
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiSetPerNodeQuota(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	userID, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	nodeID, err := urlParamInt64(r, "nodeID")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad node id")
		return
	}
	var body struct {
		TrafficQuotaBytes int64 `json:"traffic_quota_bytes"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.TrafficQuotaBytes < 0 {
		jsonErr(w, http.StatusBadRequest, "字节数无效")
		return
	}
	matched, err := execUpdateChecked(s.DB, `UPDATE user_nodes SET traffic_quota_bytes=? WHERE user_id=? AND node_id=?`,
		body.TrafficQuotaBytes, userID, nodeID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !matched {
		jsonErr(w, http.StatusNotFound, "该用户没有这个节点的授权记录")
		return
	}
	db.WriteAudit(s.DB, u.ID, "user.set_node_quota", strconv.FormatInt(userID, 10),
		fmt.Sprintf("node=%d bytes=%d", nodeID, body.TrafficQuotaBytes))
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiSetPerNodeRate(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	userID, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	nodeID, err := urlParamInt64(r, "nodeID")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad node id")
		return
	}
	var body struct {
		RateMbps int64 `json:"rate_mbps"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.RateMbps < 0 {
		jsonErr(w, http.StatusBadRequest, "限速不能为负，0 表示不限")
		return
	}
	res, err := s.DB.Exec(`UPDATE user_nodes SET rate_mbps=? WHERE user_id=? AND node_id=?`,
		body.RateMbps, userID, nodeID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		jsonErr(w, http.StatusNotFound, "尚未授权该节点")
		return
	}
	affected, _ := db.RulesAffectedByNode(s.DB, userID, nodeID)
	dispatchFailed := false
	for _, id := range affected {
		if err := s.dispatchToNode(id); err != nil {
			dispatchFailed = true
		}
	}
	db.WriteAudit(s.DB, u.ID, "user.set_node_rate", strconv.FormatInt(userID, 10),
		fmt.Sprintf("node=%d mbps=%d", nodeID, body.RateMbps))
	jsonOK(w, map[string]any{"ok": true, "dispatch_failed": dispatchFailed})
}

func (s *Server) apiResetPerNodeTraffic(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	userID, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	nodeID, err := urlParamInt64(r, "nodeID")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad node id")
		return
	}
	if err := db.ResetUserNodeTraffic(s.DB, userID, nodeID); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// re-dispatch rules that may have been excluded due to this node's quota
	affected, _ := db.RulesAffectedByNode(s.DB, userID, nodeID)
	dispatchFailed := false
	for _, n := range affected {
		if err := s.dispatchToNode(n); err != nil {
			dispatchFailed = true
		}
	}
	db.WriteAudit(s.DB, u.ID, "user.reset_node_traffic", strconv.FormatInt(userID, 10), strconv.FormatInt(nodeID, 10))
	jsonOK(w, map[string]any{"ok": true, "dispatch_failed": dispatchFailed})
}

func (s *Server) apiSetResetDays(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var body struct {
		TrafficResetDays int  `json:"traffic_reset_days"`
		TrafficResetDay  *int `json:"traffic_reset_day"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.TrafficResetDays < 0 {
		jsonErr(w, http.StatusBadRequest, "天数无效")
		return
	}
	q := `UPDATE users SET traffic_reset_days=?`
	args := []any{body.TrafficResetDays}
	if body.TrafficResetDay != nil {
		if *body.TrafficResetDay < 0 || *body.TrafficResetDay > 31 {
			jsonErr(w, http.StatusBadRequest, "清零日无效")
			return
		}
		q += `, traffic_reset_day=?`
		args = append(args, *body.TrafficResetDay)
	}
	q += ` WHERE id=?`
	args = append(args, id)
	matched, err := execUpdateChecked(s.DB, q, args...)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !matched {
		jsonErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	db.WriteAudit(s.DB, u.ID, "user.set_reset_days", strconv.FormatInt(id, 10), strconv.Itoa(body.TrafficResetDays))
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiTokenInfo(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	grantedNodes, grants, _ := db.ListNodesForUser(s.DB, u.ID)
	ruleCount, _ := db.CountRulesForUser(s.DB, u.ID)

	nodeViews := make([]map[string]any, 0, len(grantedNodes))
	for i, n := range grantedNodes {
		g := grants[i]
		nRules, _ := db.CountRulesForUserNode(s.DB, u.ID, n.ID)
		nodeViews = append(nodeViews, map[string]any{
			"name":          n.Name,
			"rule_count":    nRules,
			"traffic_used":  g.CycleRaw,
			"traffic_quota": g.TrafficQuotaBytes,
		})
	}

	var expiresAt any
	if u.ExpiresAt.Valid && u.ExpiresAt.Int64 != 0 {
		expiresAt = u.ExpiresAt.Int64
	}

	jsonOK(w, map[string]any{
		"username":              u.Username,
		"traffic_used":          u.TrafficUsedBytes,
		"traffic_quota":         u.TrafficQuotaBytes,
		"traffic_reset_days":    u.TrafficResetDays,
		"traffic_reset_day":     u.TrafficResetDay,
		"last_traffic_reset_at": u.LastTrafficResetAt,
		"expires_at":            expiresAt,
		"rule_count":            ruleCount,
		"max_forwards":          u.MaxForwards,
		"billing_rate":          u.BillingRate,
		"nodes":                 nodeViews,
	})
}

func (s *Server) apiMyGetToken(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	t, err := db.GetAPITokenByUser(s.DB, u.ID)
	if err != nil {
		jsonOK(w, map[string]any{"has_token": false})
		return
	}
	var lastUsed any
	if t.LastUsedAt.Valid {
		lastUsed = t.LastUsedAt.Int64
	}
	jsonOK(w, map[string]any{
		"has_token":    true,
		"token_prefix": t.TokenPrefix,
		"disabled":     t.Disabled,
		"created_at":   t.CreatedAt,
		"last_used_at": lastUsed,
	})
}

func (s *Server) apiMyCreateToken(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	token, err := db.CreateAPIToken(s.DB, u.ID)
	if err != nil {
		jsonErr(w, http.StatusConflict, "已存在 Token，请先删除后重新创建")
		return
	}
	jsonOK(w, map[string]any{"token": token})
}

func (s *Server) apiMyDeleteToken(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	if err := db.DeleteAPIToken(s.DB, u.ID); err != nil {
		jsonErr(w, http.StatusInternalServerError, "删除失败")
		return
	}
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiMyRefreshToken(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	token, err := db.RefreshAPIToken(s.DB, u.ID)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "无 Token 可刷新")
		return
	}
	jsonOK(w, map[string]any{"token": token})
}

func (s *Server) apiMyToggleToken(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	disabled, err := db.ToggleAPIToken(s.DB, u.ID)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "Token 不存在")
		return
	}
	jsonOK(w, map[string]any{"disabled": disabled})
}

func (s *Server) apiBatchApplyGrants(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		UserIDs []int64 `json:"user_ids"`
		Grants  []struct {
			NodeName          string `json:"node_name"`
			MaxForwards       int    `json:"max_forwards"`
			TrafficQuotaBytes int64  `json:"traffic_quota_bytes"`
		} `json:"grants"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if len(body.UserIDs) == 0 {
		jsonErr(w, http.StatusBadRequest, "请选择目标用户")
		return
	}
	if len(body.Grants) == 0 {
		jsonErr(w, http.StatusBadRequest, "请提供授权节点")
		return
	}
	names := make([]string, len(body.Grants))
	for i, g := range body.Grants {
		names[i] = g.NodeName
	}
	nameToID, err := db.NodeIDsByNames(s.DB, names)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var skipped []string
	var granted int
	for _, g := range body.Grants {
		nid, ok := nameToID[g.NodeName]
		if !ok {
			skipped = append(skipped, g.NodeName)
			continue
		}
		mf := g.MaxForwards
		if mf <= 0 {
			mf = 10
		}
		for _, uid := range body.UserIDs {
			if err := db.GrantNode(s.DB, uid, nid, mf, g.TrafficQuotaBytes); err != nil {
				jsonErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			db.WriteAudit(s.DB, u.ID, "user.grant_node", strconv.FormatInt(uid, 10), strconv.FormatInt(nid, 10))
			granted++
		}
	}

	// batch grants usually precede rule creation (no-op fanout), but
	// changing an existing grant's quota must still fan out.
	affected := map[int64]bool{}
	for _, g := range body.Grants {
		nid, ok := nameToID[g.NodeName]
		if !ok {
			continue
		}
		for _, uid := range body.UserIDs {
			ns, err := db.RulesAffectedByNode(s.DB, uid, nid)
			if err != nil {
				continue
			}
			for _, n := range ns {
				affected[n] = true
			}
		}
	}
	nodeIDs := make([]int64, 0, len(affected))
	for n := range affected {
		nodeIDs = append(nodeIDs, n)
	}
	s.apiDispatchFanout(nodeIDs)

	jsonOK(w, map[string]any{"ok": true, "granted": granted, "skipped_nodes": skipped})
}
