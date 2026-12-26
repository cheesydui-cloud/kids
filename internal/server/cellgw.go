package server

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"nft/internal/cellgw"
	"nft/internal/db"
	"nft/internal/wsproto"
)

// --- Cellular gateway (cellgw) admin API --------------------------------
//
// Phase 1 surface (design v3 §7): per-node config (settings, grouped by
// profile), enable/disable, status + counters display, and iOS profile
// (.mobileconfig) generation behind a random, expiring download path.
// The frontend card is a later phase; these endpoints are its backend.

// cellgwMinAgentVersion is the first agent release carrying the
// cellgw child + frame handling. Enabling the gateway on an older
// agent would silently do nothing there (old agents ignore unknown
// frames), so the save path refuses with an explicit error instead
// (audit L5).
const cellgwMinAgentVersion = "v0.25.0"

// agentSupportsCellgw reports whether the node's reported agent
// version can run the gateway. An empty/unparseable version fails:
// unknown is not "new enough".
func agentSupportsCellgw(version string) bool {
	if version == "" {
		return false
	}
	return semverGE(version, cellgwMinAgentVersion)
}

type cellgwNodeView struct {
	NodeID       int64               `json:"node_id"`
	Enabled      bool                `json:"enabled"`
	Config       json.RawMessage     `json:"config,omitempty"`
	Status       *db.CellgwStatusRow `json:"status,omitempty"`
	AgentVersion string              `json:"agent_version,omitempty"`
	AgentOK      bool                `json:"agent_ok"`
	// ACMECert is the panel-side view of the issued pair (parsed from
	// the stored PEM), so the card can reconcile it against the
	// agent's cert_delivery receipt fingerprint.
	ACMECert *cellgw.CertStatus `json:"acme_cert,omitempty"`
	// ExitLinkSet reports that a profile carries a stored exit share
	// link. The link itself is never sent back (audit B2): the card
	// shows "configured" and an empty field on save keeps the stored
	// value (see apiSaveCellgwNode).
	ExitLinkSet bool `json:"exit_link_set,omitempty"`
}

// pushCellgwConfig sends the node's stored gateway config to its agent
// (no-op when the agent is offline — it is re-pushed on connect). A
// node that was never configured gets no frame at all: cellgw is an
// opt-in feature and old/uninterested agents must see zero new traffic.
func (h *Hub) pushCellgwConfig(nodeID int64) {
	enabled, raw, err := db.GetCellgwConfig(h.DB, nodeID)
	if err != nil {
		return
	}
	if !enabled && raw == "" {
		return
	}
	push := h.buildCellgwPush(nodeID, enabled, raw)
	payload, err := json.Marshal(push)
	if err != nil {
		return
	}
	env := wsproto.Envelope{Type: wsproto.TypeCellgwConfig, Payload: payload}
	h.mu.RLock()
	ac := h.conns[nodeID]
	h.mu.RUnlock()
	if ac != nil {
		ac.enqueueWrite(env)
	}
}

// buildCellgwPush assembles the config frame for one node from its
// stored document. Two rewrites happen on the pushed copy only (the
// stored document is never mutated):
//   - every profile's effective GatewayIP is filled from the server's
//     full source set and stamped with its source (v0.25.6 — the
//     agent's own fill only knows its --relay-host flag, so a node
//     whose IP lives only in the server-side BackendIP otherwise ran
//     with an empty GatewayIP);
//   - ACME-sourced profiles get their issued pair attached to the
//     frame (v0.25.5). The pair lives in dedicated settings keys,
//     never in the config document — that document is echoed to the
//     browser by the GET endpoint, the key must not be.
func (h *Hub) buildCellgwPush(nodeID int64, enabled bool, raw string) wsproto.CellgwConfig {
	push := wsproto.CellgwConfig{Enabled: enabled}
	if raw == "" {
		return push
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		// Unparseable stored document: push it verbatim; the child
		// will reject it with its own error, as before.
		push.Config = json.RawMessage(raw)
		return push
	}
	if node, err := db.GetNode(h.DB, nodeID); err == nil {
		fillCellgwGatewayIPs(node, &cfg)
	}
	for _, p := range cfg.Profiles {
		if p.CertSourceOrDefault() != cellgw.CertSourceACME {
			continue
		}
		certPEM, _ := db.GetSetting(h.DB, cellgwACMECertSetting(nodeID))
		// The key is a B2 secret (cellgw.acme.key.* prefix): stored
		// AES-GCM encrypted (senc1: envelope) since v0.25.16, so it MUST
		// be read through GetSettingSecret. Plain GetSetting shipped the
		// ciphertext to the agent, whose pair check failed with
		// "tls: failed to find any PEM data in key input" (v0.25.23).
		keyPEM, _ := db.GetSettingSecret(h.DB, cellgwACMEKeySetting(nodeID))
		if certPEM != "" && keyPEM != "" {
			push.CertPEM, push.KeyPEM = certPEM, keyPEM
		}
		break
	}
	if out, err := json.Marshal(cfg); err == nil {
		push.Config = json.RawMessage(out)
	} else {
		push.Config = json.RawMessage(raw)
	}
	return push
}

// pushCellgwRestore sends the one-shot "restore configured exit"
// command to the node's agent (audit M4: the probe fallback latch had
// no recovery path at all). Never-configured nodes get no frame, same
// as config pushes.
func (h *Hub) pushCellgwRestore(nodeID int64) {
	enabled, raw, err := db.GetCellgwConfig(h.DB, nodeID)
	if err != nil || (!enabled && raw == "") {
		return
	}
	env := wsproto.Envelope{Type: wsproto.TypeCellgwRestore, Payload: json.RawMessage(`{}`)}
	h.mu.RLock()
	ac := h.conns[nodeID]
	h.mu.RUnlock()
	if ac != nil {
		ac.enqueueWrite(env)
	}
}

// ClockSkewToleranceSec bounds the node clock skew the panel calls
// normal (v0.25.12). Beyond it the precheck flags the clock and the
// card names it next to probe failures: REALITY handshakes carry a
// timestamp, and a server that sees a client minutes off silently
// treats it as unauthenticated — an EOF at handshake time, with no
// error anywhere. 120s is generous for any NTP-disciplined machine
// and far below the window that breaks REALITY.
const ClockSkewToleranceSec = 120

// injectClockSkew measures the node's clock skew from the agent's
// own reported UTC time (agent_time_unix, merged into the status by
// the daemon since v0.25.12) against the server's receive time, and
// stores the signed difference (server − agent, seconds) back into
// the status document as clock_skew_sec, so the card and the
// precheck read a number computed at receipt — never at display
// time, when the stored document is already old. Statuses without
// the agent field (older agents) pass through untouched: unknown
// skew is rendered as unknown, never as zero.
func injectClockSkew(status json.RawMessage, now time.Time) json.RawMessage {
	if len(status) == 0 {
		return status
	}
	var doc map[string]any
	if err := json.Unmarshal(status, &doc); err != nil {
		return status
	}
	raw, ok := doc["agent_time_unix"]
	if !ok {
		return status
	}
	agentUnix, ok := raw.(float64)
	if !ok || agentUnix <= 0 {
		return status
	}
	doc["clock_skew_sec"] = now.Unix() - int64(agentUnix)
	out, err := json.Marshal(doc)
	if err != nil {
		return status
	}
	return json.RawMessage(out)
}

// storedClockSkew extracts the skew the status handler injected at
// receipt time from a stored status row. ok=false means the node has
// never reported with a clock field (old agent / no status yet).
func storedClockSkew(row *db.CellgwStatusRow) (int64, bool) {
	if row == nil || len(row.Status) == 0 {
		return 0, false
	}
	var probe struct {
		ClockSkewSec *int64 `json:"clock_skew_sec"`
	}
	if err := json.Unmarshal(row.Status, &probe); err != nil || probe.ClockSkewSec == nil {
		return 0, false
	}
	return *probe.ClockSkewSec, true
}

// handleCellgwStatus stores one agent status report.
func (h *Hub) handleCellgwStatus(ac *agentConn, env wsproto.Envelope) {
	var st wsproto.CellgwStatus
	if err := json.Unmarshal(env.Payload, &st); err != nil {
		return
	}
	st.Status = injectClockSkew(st.Status, time.Now())
	if err := db.UpsertCellgwStatus(h.DB, ac.nodeID, st.Running, st.Restarts, st.LastError, st.Status); err != nil {
		log.Printf("hub: node %d cellgw status store: %v", ac.nodeID, err)
	}
}

func (s *Server) apiGetCellgwNode(w http.ResponseWriter, r *http.Request) {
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
	enabled, raw, err := db.GetCellgwConfig(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	view := cellgwNodeView{NodeID: id, Enabled: enabled, AgentVersion: node.AgentVersion, AgentOK: agentSupportsCellgw(node.AgentVersion)}
	if raw != "" {
		// Mask stored exit share links (audit B2): the full link is a
		// credential and never leaves the server again. The card shows
		// ExitLinkSet instead; saving with the field empty keeps the
		// stored link.
		var cfg cellgw.NodeConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err == nil {
			masked := false
			for i := range cfg.Profiles {
				if cfg.Profiles[i].ExitNodeLink != "" {
					cfg.Profiles[i].ExitNodeLink = ""
					masked = true
				}
			}
			if masked {
				view.ExitLinkSet = true
				if out, err := json.Marshal(cfg); err == nil {
					view.Config = json.RawMessage(out)
				} else {
					view.Config = json.RawMessage(raw)
				}
			} else {
				view.Config = json.RawMessage(raw)
			}
		} else {
			view.Config = json.RawMessage(raw)
		}
	}
	if certPEM, _ := db.GetSetting(s.DB, cellgwACMECertSetting(id)); certPEM != "" {
		if st, err := cellgw.CertStatusFromPEM([]byte(certPEM)); err == nil {
			st.ACMEState = cellgw.ACMEStateReady
			view.ACMECert = &st
		}
	}
	if st, err := db.GetCellgwStatus(s.DB, id); err == nil {
		view.Status = st
	}
	jsonOK(w, view)
}

type cellgwSaveRequest struct {
	Enabled bool            `json:"enabled"`
	Config  json.RawMessage `json:"config"`
}

// restoreCellgwStoredLinks fills empty hand-pasted exit links from the
// stored config (audit B2): the GET view never returns the stored link,
// so a card that round-trips its form would otherwise wipe it (or probe
// an empty link). Matching is by profile position, falling back to
// profile name. Repo exits are untouched — they resolve separately.
func (s *Server) restoreCellgwStoredLinks(nodeID int64, cfg *cellgw.NodeConfig) {
	_, storedRaw, err := db.GetCellgwConfig(s.DB, nodeID)
	if err != nil || storedRaw == "" {
		return
	}
	var stored cellgw.NodeConfig
	if json.Unmarshal([]byte(storedRaw), &stored) != nil {
		return
	}
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		if p.ExitKind != cellgw.ExitSingBox || p.ExitNodeLink != "" || p.ExitRepoEntryID != 0 {
			continue
		}
		if i < len(stored.Profiles) && stored.Profiles[i].ExitNodeLink != "" {
			p.ExitNodeLink = stored.Profiles[i].ExitNodeLink
			continue
		}
		for _, sp := range stored.Profiles {
			if sp.Name == p.Name && sp.ExitNodeLink != "" {
				p.ExitNodeLink = sp.ExitNodeLink
				break
			}
		}
	}
}

func (s *Server) apiSaveCellgwNode(w http.ResponseWriter, r *http.Request) {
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
	var req cellgwSaveRequest
	if err := decodeJSON(r, &req); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	// Enable gate (audit L5 + v0.25.5): enabling on an agent older
	// than the first cellgw release would be a silent no-op on the
	// node — the frame is ignored and no status ever comes back. All
	// enable-time failures are COLLECTED and reported item by item
	// (the operator fixes them one by one on the card's「启用前检查」
	// list) instead of one opaque rejection per attempt. Saving a
	// disabled config skips the gate entirely: turning things OFF
	// must always work, and since v0.25.5 saving must also work
	// before a certificate exists — the cert requirement lives here,
	// in the enable gate, not in save validation.
	var enableFailures []string
	if req.Enabled && !agentSupportsCellgw(node.AgentVersion) {
		enableFailures = append(enableFailures, fmt.Sprintf("节点 Agent 版本过低或未上报版本（当前 %q），无法启用蜂窝网关：请先把 Agent 升级到 %s 或更高版本", node.AgentVersion, cellgwMinAgentVersion))
	}
	if req.Enabled && len(req.Config) == 0 {
		enableFailures = append(enableFailures, "配置是空的：请先填好网关配置再启用")
	}
	// Validate the document the same way the child will, so a bad
	// config is refused here instead of crash-looping on the node.
	if len(req.Config) > 0 {
		var cfg cellgw.NodeConfig
		if err := json.Unmarshal(req.Config, &cfg); err != nil {
			jsonErr(w, http.StatusBadRequest, "配置 JSON 无法解析: "+err.Error())
			return
		}
		// Trim pasted whitespace everywhere first (v0.25.3): a stray
		// leading space in the domain used to fail the whole save.
		for i := range cfg.Profiles {
			cfg.Profiles[i].Normalize()
		}
		// "落地仓库" exits are resolved to their sing-box snapshot
		// BEFORE validation/storage: what gets stored (and pushed) is
		// the resolved document, so the stored config is exactly what
		// the agent will run.
		if err := s.resolveCellgwRepoExits(&cfg); err != nil {
			jsonErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// Empty link on save means "keep the stored one" (audit B2).
		s.restoreCellgwStoredLinks(id, &cfg)
		// Hand-pasted sing-box links are parse-checked NOW, with an
		// operator-readable Chinese reason, instead of failing later
		// on the node where the admin cannot see the real cause.
		for i := range cfg.Profiles {
			p := &cfg.Profiles[i]
			if p.ExitKind == cellgw.ExitSingBox && p.ExitRepoEntryID == 0 && p.ExitNodeLink != "" {
				if _, err := cellgw.SingBoxConfigJSON(p.ExitNodeLink, "127.0.0.1:1080"); err != nil {
					log.Printf("cellgw: node %d exit link rejected: %v", id, err)
					jsonErr(w, http.StatusBadRequest, "节点链接解析失败："+cellgwLinkErrorCN(err))
					return
				}
			}
		}
		// Re-marshal the (possibly rewritten) document for storage.
		if out, err := json.Marshal(cfg); err == nil {
			req.Config = out
		}
		for _, p := range cfg.Profiles {
			pp := p
			// The profile's own enabled flag follows the node's:
			// enable-only rules (whitelist required) key off it.
			pp.Enabled = req.Enabled
			// "Auto" GatewayIP: validate against the IPv4 the node
			// will actually use, resolved through the shared helper.
			// NEVER copy node.RelayHost in raw — it is legitimately
			// a domain (v0.25.3 root cause: the raw copy put the
			// node's relay domain into gateway_ip and validation
			// then rejected the program's own value). When nothing
			// resolves, the field stays empty (a valid state; the
			// agent resolves its own address at launch).
			if pp.GatewayIP == "" {
				if ip, _, _ := resolveCellgwGatewayIP(node, ""); ip != "" {
					pp.GatewayIP = ip
				}
			}
			// Save validation (v0.25.5 split): everything except the
			// certificate requirement. A config with no certificate
			// yet MUST save — the cert may not exist yet because ACME
			// issuance is triggered by this very save.
			if err := pp.ValidateForSave(); err != nil {
				if !req.Enabled {
					jsonErr(w, http.StatusBadRequest, err.Error())
					return
				}
				enableFailures = append(enableFailures, err.Error())
				continue
			}
			if req.Enabled {
				// Certificate readiness is an ENABLE-time check.
				switch pp.CertSourceOrDefault() {
				case cellgw.CertSourceACME:
					if f := s.acmeEnableFailure(id, pp); f != "" {
						enableFailures = append(enableFailures, f)
					}
				default:
					if pp.CertFile == "" || pp.KeyFile == "" {
						enableFailures = append(enableFailures, "证书或私钥文件路径没有填：DoT 监听必须有证书，请在「高级设置」里填节点本地的证书与私钥文件路径，或把证书来源切到「自动签发」")
					} else if f := s.agentCertFileFailure(id, pp); f != "" {
						enableFailures = append(enableFailures, f)
					}
				}
				// Gateway domain A record (v0.25.10): the precheck
				// could SEE a domain pointing at another machine but
				// only as a soft item the operator could click past,
				// and this gate never checked at all — an inconsistent
				// config (node IP moved, CF record not re-synced)
				// enabled legally and the phone then DoT'd to the
				// wrong host. Block ONLY on a proven mismatch: both
				// the node's IP and the domain's A records known and
				// disjoint. An unresolvable domain or unknown node
				// IP stays the precheck's soft warning, not a block
				// (a server-side DNS hiccup must not brick enables).
				if pp.Domain != "" {
					nodeIP := pp.GatewayIP
					if nodeIP == "" {
						nodeIP, _, _ = resolveCellgwGatewayIP(node, "")
					}
					if nodeIP != "" {
						if addrs, lerr := cellgwLookupIP(pp.Domain); lerr == nil {
							var v4s []string
							for _, a := range addrs {
								if v4 := a.To4(); v4 != nil {
									v4s = append(v4s, v4.String())
								}
							}
							if len(v4s) > 0 && !containsStr(v4s, nodeIP) {
								enableFailures = append(enableFailures, fmt.Sprintf("网关域名 %s 现在指向 %s，不是本节点（%s）：手机会连到别的机器，请先用「从 Cloudflare 选择」把 A 记录同步到本节点再启用", pp.Domain, strings.Join(v4s, "、"), nodeIP))
							}
						}
					}
				}
			}
		}
	}
	if len(enableFailures) > 0 {
		parts := make([]string, len(enableFailures))
		for i, f := range enableFailures {
			parts[i] = fmt.Sprintf("（%d）%s", i+1, f)
		}
		jsonErr(w, http.StatusBadRequest, "启用前检查未通过，请逐项处理："+strings.Join(parts, "；"))
		return
	}
	if err := db.SetCellgwConfig(s.DB, id, req.Enabled, string(req.Config)); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.Hub.pushCellgwConfig(id)
	// A save is the ACME trigger point: domain filled + source=acme
	// starts (or renews) issuance in the background; the card polls
	// the profile's acme_state.
	s.kickCellgwACME(id, false)
	jsonOK(w, map[string]any{"ok": true})
}

// apiCellgwRestoreExit is the panel card's "恢复所选出口" button
// (audit M4): after the probe state machine latched the exit to
// direct, this is the ONLY way back to the configured exit — manual
// on purpose, so a flapping node cannot oscillate the gateway.
func (s *Server) apiCellgwRestoreExit(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	enabled, raw, err := db.GetCellgwConfig(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !enabled || raw == "" {
		jsonErr(w, http.StatusBadRequest, "该节点未启用蜂窝网关，无需恢复出口")
		return
	}
	s.Hub.pushCellgwRestore(id)
	jsonOK(w, map[string]any{"ok": true})
}

type cellgwProfileTokenRequest struct {
	Variant string `json:"variant"`
}

// apiCellgwProfileToken mints a random download path for the node's
// iOS profile file (valid 10 minutes; the route itself also requires a
// logged-in admin session). The variant comes from the JSON body
// ({"variant":"all"}) or ?variant=, defaulting to "cellular"; each
// variant gets its own token, so both can be generated and downloaded
// independently.
func (s *Server) apiCellgwProfileToken(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	variant := r.URL.Query().Get("variant")
	if r.Body != nil && r.ContentLength != 0 {
		var req cellgwProfileTokenRequest
		if err := decodeJSON(r, &req); err != nil {
			jsonErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if req.Variant != "" {
			variant = req.Variant
		}
	}
	if variant == "" {
		variant = db.CellgwVariantCellular
	}
	if variant != db.CellgwVariantCellular && variant != db.CellgwVariantAll {
		jsonErr(w, http.StatusBadRequest, "variant 只能是 cellular 或 all")
		return
	}
	token, err := db.CreateCellgwDownload(s.DB, id, "default", variant, 10*time.Minute)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, map[string]any{"path": "/api/cellgw/profile/" + token, "variant": variant})
}

// apiCellgwProfileDownload serves the .mobileconfig for a valid token.
func (s *Server) apiCellgwProfileDownload(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	nodeID, profile, variant, ok, err := db.LookupCellgwDownload(s.DB, token)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		jsonErr(w, http.StatusNotFound, "下载链接不存在或已过期")
		return
	}
	node, err := db.GetNode(s.DB, nodeID)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	_, raw, err := db.GetCellgwConfig(s.DB, nodeID)
	if err != nil || raw == "" {
		jsonErr(w, http.StatusNotFound, "该节点尚未配置蜂窝网关")
		return
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		jsonErr(w, http.StatusInternalServerError, "配置无法解析")
		return
	}
	prof, found := cfg.Profile(profile)
	if !found {
		jsonErr(w, http.StatusNotFound, "档案不存在")
		return
	}
	gatewayIP := prof.GatewayIP
	if gatewayIP == "" {
		// Same auto resolution as everywhere else (v0.25.3): the
		// relay host may be a domain — resolve it, never use it raw.
		gatewayIP, _, _ = resolveCellgwGatewayIP(node, "")
	}
	if prof.Domain == "" {
		jsonErr(w, http.StatusBadRequest, "网关域名还没有填，无法生成描述文件")
		return
	}
	if net.ParseIP(gatewayIP) == nil {
		jsonErr(w, http.StatusBadRequest, "网关公网 IP 还定不下来：节点地址是域名且暂时解析不出 IPv4，请先在网关卡里手填「网关公网 IP」再下载")
		return
	}
	body := buildMobileconfig(prof.Domain, gatewayIP, variant)
	filename := "cellgw.mobileconfig"
	if variant == db.CellgwVariantAll {
		filename = "cellgw-all.mobileconfig"
	}
	w.Header().Set("Content-Type", "application/x-apple-aspen-config")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	_, _ = w.Write([]byte(body))
}

// buildMobileconfig renders an iOS configuration profile carrying a
// single managed-DNS payload (DNS-over-TLS). Two variants share the
// same DNS payload and differ only in scoping:
//   - "cellular": OnDemandRules apply the DNS settings on cellular and
//     disconnect them on Wi-Fi, so Wi-Fi connections hand DNS back to
//     the local network (design §1/§2).
//   - "all": no OnDemandRules at all — the DNS settings apply on every
//     interface, cellular and Wi-Fi alike. The payload identifiers get
//     an ".all" suffix so both variants can be installed side by side
//     without replacing each other.
//
// No root certificate is included — current profiles never install one.
// Any variant other than "all" renders as "cellular".
func buildMobileconfig(domain, gatewayIP, variant string) string {
	all := variant == db.CellgwVariantAll
	dnsUUID := newUUID()
	topUUID := newUUID()
	dnsIdent := "com.kids.cellgw.dns"
	topIdent := "com.kids.cellgw"
	dnsName := "蜂窝网关 DNS"
	topName := "kids 蜂窝网关"
	description := "蜂窝数据下将 DNS 交给 kids 蜂窝网关分流；连接 Wi-Fi 时自动停用。"
	if all {
		dnsIdent += ".all"
		topIdent += ".all"
		dnsName = "蜂窝网关 DNS（蜂窝+WiFi）"
		topName = "kids 蜂窝网关（蜂窝+WiFi）"
		description = "蜂窝与 Wi-Fi 下都将 DNS 交给 kids 蜂窝网关分流。注意：需登录页的公共 Wi-Fi 装这份会弹不出登录页，只建议在自己的 Wi-Fi 使用。"
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	b.WriteString("\t<key>PayloadContent</key>\n\t<array>\n\t\t<dict>\n")
	b.WriteString("\t\t\t<key>PayloadType</key>\n\t\t\t<string>com.apple.dnsSettings.managed</string>\n")
	fmt.Fprintf(&b, "\t\t\t<key>PayloadIdentifier</key>\n\t\t\t<string>%s</string>\n", dnsIdent)
	fmt.Fprintf(&b, "\t\t\t<key>PayloadUUID</key>\n\t\t\t<string>%s</string>\n", dnsUUID)
	b.WriteString("\t\t\t<key>PayloadVersion</key>\n\t\t\t<integer>1</integer>\n")
	fmt.Fprintf(&b, "\t\t\t<key>PayloadDisplayName</key>\n\t\t\t<string>%s</string>\n", dnsName)
	b.WriteString("\t\t\t<key>DNSSettings</key>\n\t\t\t<dict>\n")
	b.WriteString("\t\t\t\t<key>DNSProtocol</key>\n\t\t\t\t<string>TLS</string>\n")
	fmt.Fprintf(&b, "\t\t\t\t<key>ServerName</key>\n\t\t\t\t<string>%s</string>\n", xmlEscape(domain))
	b.WriteString("\t\t\t\t<key>ServerAddresses</key>\n\t\t\t\t<array>\n")
	fmt.Fprintf(&b, "\t\t\t\t\t<string>%s</string>\n", xmlEscape(gatewayIP))
	b.WriteString("\t\t\t\t</array>\n")
	if !all {
		// Cellular only: apply on cellular, never on Wi-Fi.
		b.WriteString("\t\t\t\t<key>OnDemandRules</key>\n\t\t\t\t<array>\n")
		b.WriteString("\t\t\t\t\t<dict>\n\t\t\t\t\t\t<key>Action</key>\n\t\t\t\t\t\t<string>Connect</string>\n\t\t\t\t\t\t<key>InterfaceTypeMatch</key>\n\t\t\t\t\t\t<string>Cellular</string>\n\t\t\t\t\t</dict>\n")
		b.WriteString("\t\t\t\t\t<dict>\n\t\t\t\t\t\t<key>Action</key>\n\t\t\t\t\t\t<string>Disconnect</string>\n\t\t\t\t\t\t<key>InterfaceTypeMatch</key>\n\t\t\t\t\t\t<string>WiFi</string>\n\t\t\t\t\t</dict>\n")
		b.WriteString("\t\t\t\t</array>\n")
	}
	b.WriteString("\t\t\t</dict>\n\t\t</dict>\n\t</array>\n")
	fmt.Fprintf(&b, "\t<key>PayloadDisplayName</key>\n\t<string>%s</string>\n", topName)
	fmt.Fprintf(&b, "\t<key>PayloadIdentifier</key>\n\t<string>%s</string>\n", topIdent)
	fmt.Fprintf(&b, "\t<key>PayloadUUID</key>\n\t<string>%s</string>\n", topUUID)
	b.WriteString("\t<key>PayloadType</key>\n\t<string>Configuration</string>\n")
	b.WriteString("\t<key>PayloadVersion</key>\n\t<integer>1</integer>\n")
	fmt.Fprintf(&b, "\t<key>PayloadDescription</key>\n\t<string>%s</string>\n", description)
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
}
