package server

import (
	"net/http"
	"strconv"
	"strings"

	"nft/internal/cloudflare"
	"nft/internal/db"
)

// nodeIPInfo is the dual-IP view of a node (v0.26.6), served with the admin
// node detail. A growing class of machines (NNB-style IX boxes) has two
// public IPv4s with different jobs: the ENTRY address the previous hop
// dials (RelayHost, with BackendIP as its Cloudflare A record) and the
// EGRESS address traffic actually leaves from — the source the next hop
// and any Po0 whitelist see. Before v0.26.6 the panel modelled only the
// entry side; the egress existed solely as the agent's hello probe, used
// for the change note and never shown.
type nodeIPInfo struct {
	EntryHost      string `json:"entry_host"`
	EntryIP        string `json:"entry_ip"`
	EntryCountry   string `json:"entry_country"`
	EgressIP       string `json:"egress_ip"`     // effective egress (see effectiveEgress)
	EgressSource   string `json:"egress_source"` // "manual" | "probed" | "observed" | "entry" | ""
	EgressManual   string `json:"egress_manual"`
	EgressProbed   string `json:"egress_probed"`
	EgressProbedAt int64  `json:"egress_probed_at"`
	// EgressObserved is the panel-observed connection source (v0.26.7),
	// served only when it is a public IPv4.
	EgressObserved        string `json:"egress_observed"`
	EgressObservedAt      int64  `json:"egress_observed_at"`
	EgressObservedCountry string `json:"egress_observed_country"`
	// EgressIsPublic says whether the effective egress is a globally
	// routable IPv4 — the only case where the whitelist badge may show.
	EgressIsPublic bool   `json:"egress_is_public"`
	EgressCountry  string `json:"egress_country"`
	// EgressProbedCountry is the probed value's own country, shown in the
	// config hint even when a manual override is in effect.
	EgressProbedCountry string `json:"egress_probed_country"`
	// WhitelistIP is the address a Po0 whitelist entry for this node must
	// name: the effective egress, since that is the source address the
	// protected landing actually sees. It is always == EgressIP; the
	// separate field keeps the whitelist semantics explicit for the UI
	// and any future consumer instead of re-deriving the precedence.
	WhitelistIP string `json:"whitelist_ip"`
	// DualIP is true when a concrete entry IP and a different concrete
	// egress IP are both known — the case the detail page warns about in
	// the CF block (the A record must keep pointing at the entry).
	DualIP bool `json:"dual_ip"`
}

// effectiveEgress applies the egress precedence for a node: the admin's
// manual override wins, then the agent-probed address, then the
// panel-observed connection source, then the entry IP (a plain single-IP
// node, whose egress is its entry by definition). Probed and observed
// values count only when they are PUBLIC IPv4 addresses (v0.26.7): a NAT
// box's self-probe is its private LAN address, which is not an egress
// identity — rows written by v0.26.6 self-heal through this filter.
func effectiveEgress(n *db.Node, entryIP string) (ip, source string) {
	if n == nil {
		return "", ""
	}
	if v := strings.TrimSpace(n.EgressIP); v != "" {
		return v, "manual"
	}
	if v := strings.TrimSpace(n.EgressIPProbed); publicIPv4(v) {
		return v, "probed"
	}
	if v := strings.TrimSpace(n.EgressIPObserved); publicIPv4(v) {
		return v, "observed"
	}
	if entryIP != "" {
		return entryIP, "entry"
	}
	return "", ""
}

// entryIPForNode resolves the node's entry IPv4: the BackendIP when one is
// set (it is the A-record value the entry domain resolves to), else the
// relay host resolved (a literal returns itself), else the last control
// connection's source address as a final fallback.
func (s *Server) entryIPForNode(n *db.Node) string {
	if n == nil {
		return ""
	}
	if v := strings.TrimSpace(n.BackendIP); cloudflare.IsIPv4(v) {
		return v
	}
	if v := sharedGeo.ipv4ForHost(n.RelayHost); v != "" {
		return v
	}
	if v := strings.TrimSpace(n.Address); cloudflare.IsIPv4(v) {
		return v
	}
	return ""
}

func (s *Server) nodeIPInfo(n *db.Node) nodeIPInfo {
	info := nodeIPInfo{}
	if n == nil {
		return info
	}
	info.EntryHost = n.RelayHost
	info.EntryIP = s.entryIPForNode(n)
	info.EntryCountry = sharedGeo.countryForHost(info.EntryIP)
	if info.EntryCountry == "" {
		info.EntryCountry = sharedGeo.countryForHost(n.RelayHost)
	}
	info.EgressManual = strings.TrimSpace(n.EgressIP)
	// Serve the probed/observed values only when they are public IPv4: a
	// private stored probe (a NAT box's LAN address, possibly written by
	// v0.26.6) must never be presented as an egress anywhere in the API.
	if v := strings.TrimSpace(n.EgressIPProbed); publicIPv4(v) {
		info.EgressProbed = v
		info.EgressProbedAt = n.EgressIPProbedAt
	}
	if v := strings.TrimSpace(n.EgressIPObserved); publicIPv4(v) {
		info.EgressObserved = v
		info.EgressObservedAt = n.EgressIPObservedAt
	}
	info.EgressIP, info.EgressSource = effectiveEgress(n, info.EntryIP)
	info.EgressCountry = sharedGeo.countryForHost(info.EgressIP)
	info.EgressProbedCountry = sharedGeo.countryForHost(info.EgressProbed)
	info.EgressObservedCountry = sharedGeo.countryForHost(info.EgressObserved)
	info.EgressIsPublic = publicIPv4(info.EgressIP)
	info.WhitelistIP = info.EgressIP
	info.DualIP = info.EntryIP != "" && info.EgressIP != "" && info.EntryIP != info.EgressIP
	return info
}

// apiSetNodeEgressIP saves (or clears, with an empty value) the admin's
// manual egress override for a node. The change is audited with the
// whitelist semantics spelled out: the value set here is the address the
// next hop's whitelist must name for this node.
func (s *Server) apiSetNodeEgressIP(w http.ResponseWriter, r *http.Request) {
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
		jsonErr(w, http.StatusBadRequest, "组合节点没有独立出口 IP，请在物理节点上设置")
		return
	}
	var body struct {
		EgressIP string `json:"egress_ip"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	ip := strings.TrimSpace(body.EgressIP)
	if ip != "" && !cloudflare.IsIPv4(ip) {
		jsonErr(w, http.StatusBadRequest, "出口 IP 必须是 IPv4 地址")
		return
	}
	if err := db.UpdateNodeEgressIP(s.DB, id, ip); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ip != "" {
		db.WriteAudit(s.DB, u.ID, "node.egress_ip", strconv.FormatInt(id, 10), "手动出口 IP="+ip+"（加白取此 IP）")
	} else {
		db.WriteAudit(s.DB, u.ID, "node.egress_ip", strconv.FormatInt(id, 10), "清除手动出口 IP（回到 Agent 探测值）")
	}
	fresh, err := db.GetNode(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"node": nodeAdminView(fresh), "ip_info": s.nodeIPInfo(fresh)})
}
