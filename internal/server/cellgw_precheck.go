package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"nft/internal/cellgw"
	"nft/internal/db"
	"nft/internal/wsproto"
)

// --- Cellgw「启用前检查」(v0.25.5) -----------------------------------------
//
// One checklist that walks the whole enable path BEFORE the operator
// presses「启用」: agent version, certificate readiness, the gateway
// domain's A record, port conflicts (853/443/80 + takeover), the
// whitelist state, and exit reachability. Server-side items are
// computed here; node-side items (ports / cert files / exit) are
// computed by the agent on a cellgw_precheck frame and read back from
// its latest status report. Every item is pass/fail/unknown with a
// plain-language reason — never one opaque total error.

// cellgwLookupIP is a seam for tests (the drill points DNS at a fake
// resolver through /etc/resolv.conf instead).
var cellgwLookupIP = net.LookupIP

// pushCellgwPrecheck asks the node's agent to run the node-side
// checks against rawCfg. Returns false when the agent is offline.
func (h *Hub) pushCellgwPrecheck(nodeID int64, rawCfg json.RawMessage) bool {
	payload, err := json.Marshal(wsproto.CellgwPrecheck{Config: rawCfg})
	if err != nil {
		return false
	}
	env := wsproto.Envelope{Type: wsproto.TypeCellgwPrecheck, Payload: payload}
	h.mu.RLock()
	ac := h.conns[nodeID]
	h.mu.RUnlock()
	if ac == nil {
		return false
	}
	ac.enqueueWrite(env)
	return true
}

// agentPrecheck mirrors the daemon's precheck result as merged into
// the child's status JSON.
type agentPrecheck struct {
	At    int64 `json:"at"`
	Ports struct {
		OK       bool     `json:"ok"`
		Detail   string   `json:"detail"`
		Blocking []string `json:"blocking"`
		Warnings []string `json:"warnings"`
	} `json:"ports"`
	Cert struct {
		OK          bool   `json:"ok"`
		Source      string `json:"source"`
		CertFile    string `json:"cert_file"`
		Detail      string `json:"detail"`
		Fingerprint string `json:"fingerprint"`
		NotAfter    int64  `json:"not_after"`
		DaysLeft    int    `json:"days_left"`
	} `json:"cert"`
	Exit struct {
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	} `json:"exit"`
	// Gateway echoes the GatewayIP (+ source) of the document the
	// agent actually probed — including any fill the agent itself
	// applied from its declared relay host (v0.25.6).
	Gateway struct {
		OK     bool   `json:"ok"`
		IP     string `json:"ip"`
		Source string `json:"source"`
		Host   string `json:"host"`
		Detail string `json:"detail"`
	} `json:"gateway"`
}

func (s *Server) agentPrecheck(nodeID int64) *agentPrecheck {
	row, err := db.GetCellgwStatus(s.DB, nodeID)
	if err != nil || row == nil || len(row.Status) == 0 {
		return nil
	}
	var probe struct {
		Precheck *agentPrecheck `json:"precheck"`
	}
	if err := json.Unmarshal(row.Status, &probe); err != nil {
		return nil
	}
	return probe.Precheck
}

// agentCertFileFailure surfaces the agent's last hands-on verdict
// about the manual cert files (from a precheck run) at enable time:
// the server cannot stat files on the node, but the agent already
// did — a fresh, path-matching negative report blocks the enable
// with the agent's own words.
func (s *Server) agentCertFileFailure(nodeID int64, p cellgw.ProfileConfig) string {
	pc := s.agentPrecheck(nodeID)
	if pc == nil || pc.Cert.CertFile == "" || pc.Cert.CertFile != p.CertFile {
		return ""
	}
	if time.Since(time.Unix(pc.At, 0)) > 24*time.Hour {
		return ""
	}
	if pc.Cert.OK {
		return ""
	}
	return "节点侧证书检查不通过：" + pc.Cert.Detail
}

type precheckItem struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	OK     *bool  `json:"ok"` // nil = 尚未知（等 Agent 回报）
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

func boolPtr(b bool) *bool { return &b }

type cellgwPrecheckRequest struct {
	Config json.RawMessage `json:"config"`
}

// apiCellgwPrecheck computes the checklist for the node's current
// form state (POST body) or, without a body, the stored config. It
// also nudges the agent to refresh the node-side items; the card
// re-polls this endpoint (or the node GET) until they land.
func (s *Server) apiCellgwPrecheck(w http.ResponseWriter, r *http.Request) {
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
	raw := ""
	if r.Body != nil && r.ContentLength != 0 {
		var req cellgwPrecheckRequest
		if err := decodeJSON(r, &req); err != nil {
			jsonErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		raw = string(req.Config)
	}
	if raw == "" {
		_, stored, err := db.GetCellgwConfig(s.DB, id)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		raw = stored
	}
	var prof cellgw.ProfileConfig
	haveProf := false
	repoErr := ""
	if raw != "" {
		var cfg cellgw.NodeConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err == nil && len(cfg.Profiles) > 0 {
			for i := range cfg.Profiles {
				cfg.Profiles[i].Normalize()
			}
			// Probe the document the agent would actually run: a
			//「落地仓库」selection arrives as kind=repo + entry id
			// with an empty link (the snapshot only exists after the
			// save path resolves it). Resolve here too, exactly like
			// save does — otherwise the agent probes an unfilled
			// link and reports「出口链接还没填」even when the config
			// was saved fine (v0.25.5 drill finding).
			if err := s.resolveCellgwRepoExits(&cfg); err != nil {
				repoErr = err.Error()
			} else {
				// A card-built document carries an empty link when one
				// is stored (audit B2 masking); probe the real one.
				s.restoreCellgwStoredLinks(id, &cfg)
				// Same fill as the formal config push (v0.25.6): the
				// agent must probe the document it would actually
				// run, with the effective GatewayIP the server
				// resolved — its own fill only knows --relay-host
				// and cannot see BackendIP.
				fillCellgwGatewayIPs(node, &cfg)
				if out, merr := json.Marshal(cfg); merr == nil {
					raw = string(out)
				}
			}
			prof = cfg.Profiles[0]
			haveProf = true
		}
	}

	// Nudge the agent first so its next status report carries fresh
	// node-side results for THIS document.
	agentOnline := s.Hub.pushCellgwPrecheck(id, json.RawMessage(raw))
	apc := s.agentPrecheck(id)
	apcFresh := apc != nil && time.Since(time.Unix(apc.At, 0)) < 15*time.Minute

	items := []precheckItem{}

	// 1) Agent version.
	verOK := agentSupportsCellgw(node.AgentVersion)
	verDetail := fmt.Sprintf("Agent 版本 %s，达标（需 ≥ %s）", node.AgentVersion, cellgwMinAgentVersion)
	if node.AgentVersion == "" {
		verDetail = "Agent 还没上报版本（节点可能不在线）"
	} else if !verOK {
		verDetail = fmt.Sprintf("Agent 版本 %s 过低：低于 %s 的 Agent 不认识网关配置，启用会被拒绝", node.AgentVersion, cellgwMinAgentVersion)
	}
	items = append(items, precheckItem{
		Key: "agent_version", Label: "Agent 版本", OK: boolPtr(verOK), Detail: verDetail,
		Fix: "到节点详情点「升级」把 Agent 升到最新版",
	})

	// 2) Certificate readiness.
	certItem := precheckItem{Key: "cert", Label: "证书"}
	if !haveProf {
		certItem.OK = boolPtr(false)
		certItem.Detail = "还没有配置：先填好网关域名等基本项并保存一次"
	} else if prof.CertSourceOrDefault() == cellgw.CertSourceACME {
		if f := s.acmeEnableFailure(id, prof); f != "" {
			certItem.OK = boolPtr(false)
			certItem.Detail = f
			certItem.Fix = "在下方证书区点「立即签发 / 重新签发」"
		} else {
			certPEM, _ := s.cellgwACMEStoredPair(id)
			st, _ := cellgw.CertStatusFromPEM([]byte(certPEM))
			certItem.OK = boolPtr(true)
			certItem.Detail = fmt.Sprintf("自动签发已就绪：到期 %s（剩 %d 天），到期前 30 天会自动续期", time.Unix(st.NotAfter, 0).Format("2006-01-02"), st.DaysLeft)
		}
	} else {
		// Manual: paths here, files on the node (agent verdict).
		switch {
		case prof.CertFile == "" || prof.KeyFile == "":
			certItem.OK = boolPtr(false)
			certItem.Detail = "证书或私钥文件路径还没填"
			certItem.Fix = "在高级设置里填节点本地路径，或把证书来源切到「自动签发」"
		case apcFresh && apc.Cert.CertFile == prof.CertFile:
			certItem.OK = boolPtr(apc.Cert.OK)
			certItem.Detail = "节点侧检查：" + apc.Cert.Detail
		default:
			certItem.Detail = fmt.Sprintf("路径已填（%s）；节点侧文件是否存在可读，等 Agent 回报（节点在线时点检查后几秒）", prof.CertFile)
		}
	}
	items = append(items, certItem)

	// 3) Gateway domain A record.
	domItem := precheckItem{Key: "domain_a", Label: "网关域名解析"}
	if !haveProf || prof.Domain == "" {
		domItem.OK = boolPtr(false)
		domItem.Detail = "网关域名还没填"
		domItem.Fix = "填好域名，或用「从 Cloudflare 选择」自动同步 A 记录"
	} else {
		nodeIP, _, _ := resolveCellgwGatewayIP(node, prof.GatewayIP)
		addrs, lerr := cellgwLookupIP(prof.Domain)
		var v4s []string
		if lerr == nil {
			for _, a := range addrs {
				if v4 := a.To4(); v4 != nil {
					v4s = append(v4s, v4.String())
				}
			}
		}
		switch {
		case nodeIP == "":
			domItem.OK = boolPtr(false)
			domItem.Detail = "节点的公网 IP 还定不下来，没法核对 A 记录"
			domItem.Fix = "确认节点对外地址可解析，或手填「网关公网 IP」"
		case lerr != nil || len(v4s) == 0:
			domItem.OK = boolPtr(false)
			domItem.Detail = fmt.Sprintf("%s 现在解析不出 A 记录：手机找不到网关，描述文件装上也连不上", prof.Domain)
			domItem.Fix = "用「从 Cloudflare 选择」把 A 记录同步到本节点，或检查域名拼写"
		case containsStr(v4s, nodeIP):
			domItem.OK = boolPtr(true)
			domItem.Detail = fmt.Sprintf("%s → %s，正是本节点", prof.Domain, nodeIP)
		default:
			domItem.OK = boolPtr(false)
			domItem.Detail = fmt.Sprintf("%s 现在指向 %s，不是本节点（%s）：手机会连到别的机器", prof.Domain, strings.Join(v4s, "、"), nodeIP)
			domItem.Fix = "用「从 Cloudflare 选择」把 A 记录改到本节点"
		}
	}
	items = append(items, domItem)

	// 3b) Gateway public IP — the value the pushed document carries
	// (v0.25.6). Until this version the agent-side port check folded
	// "GatewayIP unknown" into the port item as a blocking conflict,
	// hiding the real port verdict; it is its own item now. The
	// server-side fill above is authoritative; the agent's fresh echo
	// covers the case where only the agent's own fallback (its
	// declared relay host) could produce an IP.
	gwItem := precheckItem{Key: "gateway_ip", Label: "网关公网 IP"}
	switch {
	case !haveProf:
		gwItem.OK = boolPtr(false)
		gwItem.Detail = "还没有配置：先填好网关域名等基本项并保存一次"
	case prof.GatewayIP != "":
		gwItem.OK = boolPtr(true)
		src := cellgwIPSourceCN(prof.GatewayIPSource, prof.GatewayIPSourceHost)
		if src == "" {
			src = "手填"
		}
		gwItem.Detail = fmt.Sprintf("%s · 来源：%s（下发给节点的就是这个值）", prof.GatewayIP, src)
	case apcFresh && apc.Gateway.IP != "":
		gwItem.OK = boolPtr(true)
		gwItem.Detail = fmt.Sprintf("%s · 来源：%s（节点侧回执确认）", apc.Gateway.IP, cellgwIPSourceCN(apc.Gateway.Source, apc.Gateway.Host))
	default:
		gwItem.OK = boolPtr(false)
		gwItem.Detail = "网关公网 IP 还定不下来：服务端与节点都没能解析出可用地址。国外域名会没法回答给手机——手机拿不到网关地址，网关也就接不到连接"
		gwItem.Fix = "确认节点对外地址（域名）可解析，或在卡片里手填「网关公网 IP」"
	}
	items = append(items, gwItem)

	// 3c) Save validation (v0.25.10): the precheck used to skip
	// ValidateForSave entirely, so a document could precheck all
	// green and then be REFUSED at save time (bad CIDR, bad upstream
	// URL, unfilled exit) — precheck looked complete but wasn't the
	// same gate. Run it here on the resolved document; the whitelist
	// rule is left to item 5 (Enabled=false skips only that rule).
	if haveProf {
		vp := prof
		vp.Enabled = false
		cvItem := precheckItem{Key: "config_valid", Label: "配置校验"}
		if err := vp.ValidateForSave(); err != nil {
			cvItem.OK = boolPtr(false)
			cvItem.Detail = err.Error()
			cvItem.Fix = "按上面原因改好后再保存"
		} else {
			cvItem.OK = boolPtr(true)
			cvItem.Detail = "配置能通过保存校验（域名 / 白名单格式 / 上游地址 / 出口都合法）"
		}
		items = append(items, cvItem)
	}

	// 4) Port conflicts (agent-side).
	portItem := precheckItem{Key: "ports", Label: "端口冲突（853 / 443 / 80 / 接管口）"}
	if apcFresh {
		portItem.OK = boolPtr(apc.Ports.OK)
		portItem.Detail = apc.Ports.Detail
		if len(apc.Ports.Warnings) > 0 {
			portItem.Detail += "；提示：" + strings.Join(apc.Ports.Warnings, "；")
		}
		if !apc.Ports.OK {
			portItem.Fix = "按上面原因改掉占用的转发规则，或在高级设置里换端口"
		}
	} else if !agentOnline {
		portItem.Detail = "节点不在线，暂时检查不了端口（节点上线后点「重新检查」）"
	} else {
		portItem.Detail = "已让节点自查，几秒后点「重新检查」看结果"
	}
	items = append(items, portItem)

	// 4b) Protected ports (v0.25.12): the takeover REDIRECT used to
	// swallow EVERY port on the gateway IP except 853/15001 — SSH
	// included — and locked the operator out of his own node (sshd
	// speaks first, the proxy waits for a client byte, the
	// connection dies before the handshake). The renderer now
	// excludes the protected set; this item exists for the case the
	// operator edited the set and dropped 22 from it. It is a loud
	// warning, NOT a hard block (a node whose SSH moved to a custom
	// port is legitimate) — it stays out of the card's HARD_KEYS, so
	// enabling remains possible after an explicit confirm.
	if haveProf {
		items = append(items, cellgwProtectedPortsItem(prof))
	}

	// 4c) Node clock skew (v0.25.12): measured by the status handler
	// at receipt time from the agent's own reported UTC clock. An
	// unknown skew (old agent) is reported as unknown, never as 0.
	items = append(items, s.cellgwClockItem(id))

	// 5) Whitelist.
	wlItem := precheckItem{Key: "whitelist", Label: "来源白名单"}
	switch {
	case !haveProf:
		wlItem.OK = boolPtr(false)
		wlItem.Detail = "还没有配置"
	case len(prof.ClientCIDRs) == 0 && !prof.ObserveOnly:
		wlItem.OK = boolPtr(false)
		wlItem.Detail = "白名单是空的、观察模式也没开：这样启用会被拦（谁都连不上）。第一次用建议先开观察模式收集你手机的来源网段，攒够了点「加入白名单」再关掉观察模式"
		wlItem.Fix = "点启用时选「先开观察模式」，或先填运营商 NAT 网段"
	case len(prof.ClientCIDRs) == 0 && prof.ObserveOnly:
		wlItem.OK = boolPtr(true)
		wlItem.Detail = "观察模式中：不拦截任何来源（只记录来源段）。这是收集网段的临时状态，攒够后请把来源段加入白名单并关掉观察模式"
	default:
		wlItem.OK = boolPtr(true)
		wlItem.Detail = fmt.Sprintf("已填 %d 条网段", len(prof.ClientCIDRs))
	}
	items = append(items, wlItem)

	// 6) Exit reachability (agent-side).
	exitItem := precheckItem{Key: "exit", Label: "出口连通性"}
	if repoErr != "" {
		// The repo selection itself is broken (entry gone/unusable):
		// that IS the exit verdict, no agent probe needed.
		exitItem.OK = boolPtr(false)
		exitItem.Detail = repoErr
		exitItem.Fix = "到「落地仓库」确认条目可用，或换一个出口"
	} else if apcFresh {
		exitItem.OK = boolPtr(apc.Exit.OK)
		exitItem.Detail = apc.Exit.Detail
	} else if !agentOnline {
		exitItem.Detail = "节点不在线，暂时探不了出口"
	} else {
		exitItem.Detail = "已让节点探活，几秒后点「重新检查」看结果"
	}
	items = append(items, exitItem)

	resp := map[string]any{
		"items":         items,
		"agent_online":  agentOnline,
		"checked_at":    time.Now().Unix(),
		"agent_checked": nil,
	}
	if apc != nil {
		resp["agent_checked"] = apc.At
	}
	jsonOK(w, resp)
}

// cellgwProtectedPortsItem renders the SSH-protection verdict for
// the profile's effective protected-port set (pure: the caller has
// the profile already). See the call site for why a missing 22 is a
// warning rather than a hard failure.
func cellgwProtectedPortsItem(prof cellgw.ProfileConfig) precheckItem {
	item := precheckItem{Key: "protected_ports", Label: "接管排除端口（SSH 保护）"}
	ports := prof.EffectiveProtectedPorts()
	names := make([]string, len(ports))
	hasSSH := false
	for i, n := range ports {
		names[i] = fmt.Sprintf("%d", n)
		if n == cellgw.SSHPort {
			hasSSH = true
		}
	}
	if hasSSH {
		item.OK = boolPtr(true)
		if len(names) > 0 {
			item.Detail = fmt.Sprintf("排除集为 { %s }：发往这些端口的连接直达节点自己的服务（SSH 等），不会被网关接管", strings.Join(names, ", "))
		} else {
			item.Detail = "排除集含 22：SSH 不会被网关接管"
		}
		return item
	}
	item.OK = boolPtr(false)
	item.Detail = "⚠ 排除集里没有 22（SSH）：启用后，发往本机 22 端口的连接会被接管代理吞掉——SSH 是服务端先说话的协议，被接管后握手前就会断开，你会被锁在自己机器外面（已在真机发生过）。除非这台机的 SSH 已经改到别的端口、且那个端口在排除集里，否则不要这样启用"
	item.Fix = "在高级设置「接管排除端口」里把 22 加回来（SSH 改过端口的，把新端口填进去）"
	return item
}

// cellgwClockItem renders the node-clock verdict from the skew the
// status handler last measured for this node.
func (s *Server) cellgwClockItem(nodeID int64) precheckItem {
	item := precheckItem{Key: "clock_skew", Label: "节点时钟"}
	row, err := db.GetCellgwStatus(s.DB, nodeID)
	skew, ok := storedClockSkew(row)
	if err != nil || !ok {
		item.Detail = "还没有节点时钟数据：等节点 Agent 上报一次状态后再看（v0.25.12 之前的 Agent 不上报本机时间，升到最新版后自动出现）"
		return item
	}
	abs := skew
	if abs < 0 {
		abs = -abs
	}
	if abs <= ClockSkewToleranceSec {
		item.OK = boolPtr(true)
		item.Detail = fmt.Sprintf("节点时钟与面板偏差约 %d 秒，在容差（%d 秒）内", abs, ClockSkewToleranceSec)
		return item
	}
	item.OK = boolPtr(false)
	item.Detail = fmt.Sprintf("节点时钟偏差约 %d 秒（面板 − 节点 = %+d 秒），超过 %d 秒容差：REALITY 类握手带时间戳，偏差过大时落地服务器会把连接当未授权直接关断，sing-box 日志里只留一句握手 EOF——这是当前出口 vless 拨不通的头号嫌疑", abs, skew, ClockSkewToleranceSec)
	item.Fix = "在节点上开启 NTP 时间同步（如 systemctl enable --now systemd-timesyncd），确认 date 显示的时间回正后重新检查"
	return item
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
