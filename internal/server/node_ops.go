package server

import (
	"log"
	"net/http"
	"strconv"
	"time"

	"nft/internal/db"
)

// adminNodeView promotes the admin-only node operations metadata that db.Node
// keeps hidden (json:"-") so it can never leak to tenant responses.
type adminNodeView struct {
	*db.Node
	GroupID              int64    `json:"group_id"`
	GroupName            string   `json:"group_name"`
	Remark               string   `json:"remark"`
	ExpiresAt            int64    `json:"expires_at"`
	MonthlyCostCents     int64    `json:"monthly_cost_cents"`
	LastDisconnectReason string   `json:"last_disconnect_reason"`
	LastDisconnectAt     int64    `json:"last_disconnect_at"`
	EgressNote           string   `json:"egress_note"`
	ResourceWarning      string   `json:"resource_warning"`
	UpgradeAttention     string   `json:"upgrade_attention,omitempty"`
	RuleCount            int      `json:"rule_count"`
	UserCount            int      `json:"user_count"`
	DownHops             []string `json:"down_hops,omitempty"`
	// Traffic pack (v0.26.8): configured size/reset day plus the current
	// cycle's physical usage, filled by adminViews/pack fill helpers.
	TrafficPackBytes int64 `json:"traffic_pack_bytes"`
	TrafficResetDay  int   `json:"traffic_reset_day"`
	PackUsedBytes    int64 `json:"pack_used_bytes"`
	PackCycleStart   int64 `json:"pack_cycle_start"`
}

func (s *Server) adminViews(nodes []*db.Node, lv, sha string, now time.Time) []adminNodeView {
	impact, err := db.NodeImpactByNode(s.DB)
	if err != nil {
		log.Printf("nodes: impact: %v", err)
		impact = map[int64]db.NodeImpact{}
	}
	views := make([]adminNodeView, len(nodes))
	for i, n := range nodes {
		v := nodeAdminView(n)
		if n != nil {
			v.UpgradeAttention = upgradeAttention(n, lv, sha, now)
			v.RuleCount = impact[n.ID].Rules
			v.UserCount = impact[n.ID].Users
			v.DownHops = downHopNames(n)
			s.fillPackUsage(&v, n, now)
		}
		views[i] = v
	}
	return views
}

// fillPackUsage computes the current pack cycle's physical usage for one
// admin view. Nodes without a pack keep zeroes.
func (s *Server) fillPackUsage(v *adminNodeView, n *db.Node, now time.Time) {
	if n == nil {
		return
	}
	v.TrafficPackBytes = n.TrafficPackBytes
	v.TrafficResetDay = n.TrafficResetDay
	if n.TrafficPackBytes <= 0 {
		return
	}
	used, start, err := s.packUsage(n, now)
	if err != nil {
		log.Printf("nodes: pack usage %d: %v", n.ID, err)
		return
	}
	v.PackUsedBytes = used
	v.PackCycleStart = start.Unix()
}

func nodeAdminView(n *db.Node) adminNodeView {
	if n == nil {
		return adminNodeView{}
	}
	return adminNodeView{
		Node:                 n,
		GroupID:              n.GroupID,
		GroupName:            n.GroupName,
		Remark:               n.Remark,
		ExpiresAt:            n.ExpiresAt,
		MonthlyCostCents:     n.MonthlyCostCents,
		LastDisconnectReason: n.LastDisconnectReason,
		LastDisconnectAt:     n.LastDisconnectAt,
		EgressNote:           n.EgressNote,
		ResourceWarning:      n.ResourceWarning,
	}
}

// apiListNodeFolders returns the admin node folders plus the ungrouped count.
func (s *Server) apiListNodeFolders(w http.ResponseWriter, r *http.Request) {
	folders, err := db.ListNodeFolders(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if folders == nil {
		folders = []*db.Folder{}
	}
	ungrouped, err := db.UngroupedNodeCount(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"folders": folders, "ungrouped": ungrouped})
}

func (s *Server) apiCreateNodeFolder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	f, err := db.CreateNodeFolder(s.DB, body.Name)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if u := userFromCtx(r.Context()); u != nil {
		db.WriteAudit(s.DB, u.ID, "node_folder.create", strconv.FormatInt(f.ID, 10), f.Name)
	}
	jsonOK(w, f)
}

func (s *Server) apiRenameNodeFolder(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := db.RenameNodeFolder(s.DB, id, body.Name); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if u := userFromCtx(r.Context()); u != nil {
		db.WriteAudit(s.DB, u.ID, "node_folder.rename", strconv.FormatInt(id, 10), body.Name)
	}
	jsonOK(w, map[string]any{"ok": true})
}

func (s *Server) apiDeleteNodeFolder(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := db.DeleteNodeFolder(s.DB, id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if u := userFromCtx(r.Context()); u != nil {
		db.WriteAudit(s.DB, u.ID, "node_folder.delete", strconv.FormatInt(id, 10), "")
	}
	jsonOK(w, map[string]any{"ok": true})
}

// apiUpdateNodeOps writes the admin-only operations metadata for one node:
// remark, renewal date, monthly cost and (optionally) folder membership.
// Omitted JSON fields keep their current value.
func (s *Server) apiUpdateNodeOps(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var body struct {
		Remark           *string `json:"remark"`
		ExpiresAt        *int64  `json:"expires_at"`
		MonthlyCostCents *int64  `json:"monthly_cost_cents"`
		GroupID          *int64  `json:"group_id"`
		TrafficPackBytes *int64  `json:"traffic_pack_bytes"`
		TrafficResetDay  *int    `json:"traffic_reset_day"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	cur, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	remark, expiresAt, cost := cur.Remark, cur.ExpiresAt, cur.MonthlyCostCents
	if body.Remark != nil {
		remark = *body.Remark
	}
	if body.ExpiresAt != nil {
		expiresAt = *body.ExpiresAt
	}
	if body.MonthlyCostCents != nil {
		cost = *body.MonthlyCostCents
	}
	if err := db.UpdateNodeOpsFields(s.DB, id, remark, expiresAt, cost); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.TrafficPackBytes != nil || body.TrafficResetDay != nil {
		pack, day := cur.TrafficPackBytes, cur.TrafficResetDay
		if body.TrafficPackBytes != nil {
			if *body.TrafficPackBytes < 0 {
				jsonErr(w, http.StatusBadRequest, "流量包不能为负")
				return
			}
			pack = *body.TrafficPackBytes
		}
		if body.TrafficResetDay != nil {
			if *body.TrafficResetDay < 0 || *body.TrafficResetDay > 31 {
				jsonErr(w, http.StatusBadRequest, "流量重置日需在 0-31 之间（0=自然月）")
				return
			}
			day = *body.TrafficResetDay
		}
		if err := db.UpdateNodeTrafficPack(s.DB, id, pack, day); err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.GroupID != nil {
		if err := db.SetNodeFolder(s.DB, id, *body.GroupID); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if u := userFromCtx(r.Context()); u != nil {
		db.WriteAudit(s.DB, u.ID, "node.ops_update", strconv.FormatInt(id, 10), cur.Name)
	}
	updated, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	view := nodeAdminView(updated)
	s.fillPackUsage(&view, updated, time.Now())
	jsonOK(w, view)
}
