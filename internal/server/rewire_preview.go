package server

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"nft/internal/db"
	"nft/internal/netguard"
)

// Topology drag-rewire preview (design: 拓扑交互设计稿 §4.3). The drag
// gesture on the topology graph is only a gesture: before anything is
// submitted, this endpoint re-runs the same checks the real submit path
// applies (binding-graph expansion, owner grants, forward quota, exit
// policy) and reports them item by item for the confirm dialog. It is
// strictly read-only — the actual change still goes through
// PUT /api/rules/{id} (apiUpdateRule → RegenerateRule), which re-validates
// everything; a preview pass is never a substitute for the submit checks.

type rewireCheck struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

func (s *Server) apiRewirePreview(w http.ResponseWriter, r *http.Request) {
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
		ViaNodeIDs []int64 `json:"via_node_ids"`
		Exit       string  `json:"exit"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.ViaNodeIDs == nil {
		body.ViaNodeIDs = []int64{}
	}
	exitHost, exitPort, err := parseExit(body.Exit)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	exitStr := net.JoinHostPort(exitHost, strconv.Itoa(exitPort))

	nodeName := func(nid int64) string {
		if n, err := db.GetNode(s.DB, nid); err == nil && n != nil {
			return n.Name
		}
		return fmt.Sprintf("#%d", nid)
	}

	checks := []rewireCheck{}
	allOK := true
	add := func(c rewireCheck) {
		if !c.OK {
			allOK = false
		}
		checks = append(checks, c)
	}

	// --- structural path check: same expansion the submit path uses ---
	oldHops, _ := db.ListRuleHops(s.DB, id)
	hops, _, herr := s.hopsForChain(rl.NodeID, body.ViaNodeIDs, "", "")
	if herr == nil && len(hops) > 0 && len(oldHops) > 0 {
		// Mirror apiUpdateRule: a same-entry edit keeps the exit hop's
		// stored mode when the request carries none.
		hops[len(hops)-1].Mode = oldHops[len(oldHops)-1].Mode
	}
	pathOK := herr == nil
	pathMsg := "新路径与绑定图、节点角色一致"
	if herr != nil {
		pathMsg = herr.Error()
	}
	if verr := validateExitTarget(exitHost, netguard.TierAdmin); verr != nil {
		pathOK = false
		pathMsg = verr.Error()
	}
	// Logical-level duplicates are a physical duplicate in the expansion
	// too, but name them here so the dialog can point at the drag target.
	seen := map[int64]bool{rl.NodeID: true}
	for _, v := range body.ViaNodeIDs {
		if seen[v] {
			pathOK = false
			pathMsg = fmt.Sprintf("节点「%s」在链路中重复", nodeName(v))
			break
		}
		seen[v] = true
	}
	add(rewireCheck{Key: "path", Label: "路径合法性", OK: pathOK, Message: pathMsg})

	// --- owner (for grant/quota checks) ---
	var owner *db.User
	if rl.OwnerID.Valid {
		owner, _ = db.GetUserByID(s.DB, rl.OwnerID.Int64)
	}
	userOwned := owner != nil && owner.Role == "user"

	// --- grant check (mirrors the switch executor's edit-path check) ---
	if userOwned {
		grantOK, grantMsg := true, "归属用户已授权新路径的全部节点"
		for _, nid := range append([]int64{rl.NodeID}, body.ViaNodeIDs...) {
			if nid == 0 {
				continue
			}
			if _, err := db.GetNodeGrant(s.DB, owner.ID, nid); err != nil {
				grantOK = false
				grantMsg = fmt.Sprintf("该用户未授权此节点：%s", nodeName(nid))
				break
			}
		}
		add(rewireCheck{Key: "grant", Label: "授权", OK: grantOK, Message: grantMsg})
	} else {
		add(rewireCheck{Key: "grant", Label: "授权", OK: true, Message: "管理员自有规则，无需节点授权"})
	}

	// --- billing caliber (informational; never hard-fails) ---
	billMsg := "计费仍按末跳计一次，口径不变"
	if herr == nil && len(hops) != len(oldHops) {
		billMsg = fmt.Sprintf("计费仍按末跳计一次；跳数 %d → %d，不改变计费口径", len(oldHops), len(hops))
	}
	add(rewireCheck{Key: "billing", Label: "计费", OK: true, Message: billMsg})

	// --- quota re-check by the new hop count (user-owned rules only) ---
	if userOwned {
		if herr != nil {
			add(rewireCheck{Key: "quota", Label: "配额复查", OK: false, Message: "路径不合法，无法复查配额"})
		} else {
			tx, terr := s.DB.Begin()
			if terr != nil {
				jsonErr(w, http.StatusInternalServerError, terr.Error())
				return
			}
			qerr := s.checkUserRuleQuota(tx, owner, len(hops), len(oldHops))
			_ = tx.Rollback()
			if qerr != nil {
				add(rewireCheck{Key: "quota", Label: "配额复查", OK: false, Message: qerr.Error()})
			} else {
				add(rewireCheck{Key: "quota", Label: "配额复查", OK: true, Message: "按新链跳数复查，转发配额充足"})
			}
		}
	} else {
		add(rewireCheck{Key: "quota", Label: "配额复查", OK: true, Message: "管理员规则不受转发数配额限制"})
	}

	// --- exit protocol label (informational; the rule form imposes no
	// transport restriction on exits either, so preview must not be
	// stricter than the real submit path) ---
	protoMsg := "自定义出口，无协议标签限制（与表单口径一致）"
	if entries, err := db.ListNodeRepo(s.DB); err == nil {
		for _, e := range entries {
			if e.Host == exitHost && e.Port == exitPort {
				protoMsg = fmt.Sprintf("出口为落地仓库节点（协议 %s），仓库未标注传输层限制，与表单口径一致", e.Protocol)
				break
			}
		}
	}
	add(rewireCheck{Key: "protocol", Label: "协议", OK: true, Message: protoMsg})

	// --- entry endpoint stays put ---
	entryNode, _ := db.GetNode(s.DB, rl.NodeID)
	entryEndpoint := ""
	if entryNode != nil {
		entryEndpoint, _ = db.EntryAddresses(rl.EntryFamily, entryNode.RelayHost, entryNode.RelayHostV6, rl.EntryListenPort)
	}
	epMsg := "入口端口保持不变，客户端地址无需更改"
	if entryEndpoint != "" {
		epMsg = fmt.Sprintf("入口端口保持不变：%s，客户端地址无需更改", entryEndpoint)
	}
	add(rewireCheck{Key: "entry_port", Label: "入口端口", OK: true, Message: epMsg})

	// --- target status: every node on the new logical path online +
	// the final leg's sampled latency (trend caliber) ---
	_, _, segCache, _ := s.lgContext()
	now := time.Now().Unix()
	targetOK, targetMsg := true, ""
	logical := append([]int64{rl.NodeID}, body.ViaNodeIDs...)
	for _, nid := range logical {
		n, nerr := db.GetNode(s.DB, nid)
		if nerr != nil || n == nil {
			targetOK = false
			targetMsg = fmt.Sprintf("节点 %d 不存在", nid)
			break
		}
		if s.engineNodeDown(n, now) {
			targetOK = false
			targetMsg = fmt.Sprintf("节点「%s」当前离线", n.Name)
			break
		}
	}
	if targetOK {
		last := logical[len(logical)-1]
		q := segCache[segRef{From: last, To: 0, Target: exitStr}]
		if q != nil && q.Samples > 0 && q.LastOKAt > 0 {
			targetMsg = fmt.Sprintf("目标节点在线；目标段近期采样延迟约 %.0f ms（趋势口径，非整链实测）", q.EwmaMs)
		} else {
			targetMsg = "目标节点在线；目标段暂无采样数据"
		}
	}
	add(rewireCheck{Key: "target", Label: "目标状态", OK: targetOK, Message: targetMsg})

	resolved := make([]map[string]any, 0, len(logical))
	for _, nid := range logical {
		resolved = append(resolved, map[string]any{"node_id": nid, "name": nodeName(nid)})
	}
	jsonOK(w, map[string]any{
		"ok":             allOK,
		"checks":         checks,
		"resolved_path":  resolved,
		"exit":           exitStr,
		"entry_endpoint": entryEndpoint,
	})
}
