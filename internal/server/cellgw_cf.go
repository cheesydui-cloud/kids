package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"nft/internal/cellgw"
	"nft/internal/cloudflare"
	"nft/internal/db"
)

// --- Cellgw × Cloudflare DNS sync ---------------------------------------
//
// The gateway domain needs a public A record pointing at the node, or
// phones can never reach the DoT listener. Instead of asking the admin
// to hand-edit DNS, the panel card can pick a zone from the SAME
// Cloudflare account the landing repo already syncs against: the token
// comes from the existing settings (cf_api_token / cf_api_base), the
// client is the existing internal/cloudflare package — no second
// credential store. Every failure (no token, no permission, zone
// missing, CF API error) is returned verbatim; the sync state fields
// on the profile are written only after CF confirms the record.

// cellgwCFClient builds a CF client from the shared settings, exactly
// like cfClientAndZone but without resolving a zone.
func (s *Server) cellgwCFClient() (*cloudflare.Client, error) {
	token, _ := db.GetSettingSecret(s.DB, "cf_api_token")
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("未配置 Cloudflare API Token（请先到落地仓库的 CF 同步设置里配置）")
	}
	cli := &cloudflare.Client{Token: cloudflare.SanitizeAPIToken(token)}
	if base, _ := db.GetSetting(s.DB, "cf_api_base"); strings.TrimSpace(base) != "" {
		cli.BaseURL = strings.TrimSpace(base)
	}
	return cli, nil
}

func (s *Server) cellgwCFConfigured() bool {
	token, _ := db.GetSettingSecret(s.DB, "cf_api_token")
	return strings.TrimSpace(token) != ""
}

// apiCellgwCFZones lists the zones visible to the shared CF token.
// A missing token is NOT an error: the card renders the picker greyed
// out with a hint, so it gets {configured:false} with the reason.
func (s *Server) apiCellgwCFZones(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if !s.cellgwCFConfigured() {
		jsonOK(w, map[string]any{
			"configured": false,
			"message":    "未配置 Cloudflare API Token，请先到落地仓库的 CF 同步设置里配置",
			"zones":      []cloudflare.Zone{},
		})
		return
	}
	cli, err := s.cellgwCFClient()
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	zones, err := cli.ListZones(r.Context())
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if zones == nil {
		zones = []cloudflare.Zone{}
	}
	jsonOK(w, map[string]any{"configured": true, "zones": zones})
}

// apiCellgwCFRecords lists A records of one zone (?zone_id=).
func (s *Server) apiCellgwCFRecords(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	zoneID := strings.TrimSpace(r.URL.Query().Get("zone_id"))
	if zoneID == "" {
		jsonErr(w, http.StatusBadRequest, "缺少 zone_id")
		return
	}
	cli, err := s.cellgwCFClient()
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	recs, err := cli.ListARecords(r.Context(), zoneID)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	jsonOK(w, map[string]any{"zone_id": zoneID, "records": recs})
}

var cellgwPrefixRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

type cellgwCFSyncRequest struct {
	ZoneID   string `json:"zone_id"`
	ZoneName string `json:"zone_name"`
	Prefix   string `json:"prefix"`
}

// apiCellgwCFSync upserts the A record <prefix>.<zone> → node public IP
// and, only after CF confirms, writes the domain + sync state back
// into the node's stored gateway config (and re-pushes it).
func (s *Server) apiCellgwCFSync(w http.ResponseWriter, r *http.Request) {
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
	var req cellgwCFSyncRequest
	if err := decodeJSON(r, &req); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	prefix := strings.TrimSpace(strings.ToLower(req.Prefix))
	if !cellgwPrefixRe.MatchString(prefix) {
		jsonErr(w, http.StatusBadRequest, "子域名前缀不合法（只能是小写字母、数字、连字符，如 gw）")
		return
	}
	cli, err := s.cellgwCFClient()
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	zoneID := strings.TrimSpace(req.ZoneID)
	zoneName := strings.TrimSpace(strings.ToLower(req.ZoneName))
	if zoneID == "" && zoneName == "" {
		jsonErr(w, http.StatusBadRequest, "请先选择域名（Zone）")
		return
	}
	if zoneID == "" {
		zoneID, err = cli.ResolveZoneID(r.Context(), zoneName)
		if err != nil {
			jsonErr(w, http.StatusBadGateway, err.Error())
			return
		}
	} else if zoneName == "" {
		// Only the id was given — find its name for the FQDN.
		zones, zerr := cli.ListZones(r.Context())
		if zerr != nil {
			jsonErr(w, http.StatusBadGateway, zerr.Error())
			return
		}
		for _, z := range zones {
			if z.ID == zoneID {
				zoneName = z.Name
				break
			}
		}
		if zoneName == "" {
			jsonErr(w, http.StatusBadGateway, fmt.Sprintf("在 Cloudflare 账户里找不到 Zone ID %q（请确认 Token 有权限）", zoneID))
			return
		}
	}
	fqdn := prefix + "." + strings.TrimSuffix(zoneName, ".")

	// Load (or seed) the stored config; the sync writes back into the
	// default profile so the card, the profile download and the agent
	// all see the same domain.
	enabled, raw, err := db.GetCellgwConfig(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var cfg cellgw.NodeConfig
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			jsonErr(w, http.StatusInternalServerError, "已存配置无法解析: "+err.Error())
			return
		}
	}
	if len(cfg.Profiles) == 0 {
		cfg.Profiles = []cellgw.ProfileConfig{cellgw.DefaultProfile()}
	}
	prof := cfg.Profiles[0]
	prof.Normalize()

	// A hand-filled value that is not IPv4 is the operator's own
	// typo — say so directly instead of falling through to auto.
	if v := strings.TrimSpace(prof.GatewayIP); v != "" && !cloudflare.IsIPv4(v) {
		jsonErr(w, http.StatusBadRequest, fmt.Sprintf("「网关公网 IP」手填值 %q 不是 IPv4 地址，无法写 A 记录：请改成数字形式的 IP，或清空让系统自动取节点地址", v))
		return
	}
	// Auto value (v0.25.3): the node's relay host is an address OR A
	// DOMAIN by design — resolve through the shared helper (literal
	// IP → BackendIP → DNS resolution of the relay domain). The
	// domain itself is never written into any IP field.
	ip, ipSource, ipHost := resolveCellgwGatewayIP(node, prof.GatewayIP)
	if ip == "" {
		host := strings.TrimSpace(node.RelayHost)
		if host != "" && net.ParseIP(host) == nil {
			jsonErr(w, http.StatusBadRequest, fmt.Sprintf("节点地址 %s 解析不出 IPv4，CF 同步用不了：请检查该节点的中转地址是否能正常解析，或在「网关公网 IP」里手填 IPv4 再同步", host))
		} else {
			jsonErr(w, http.StatusBadRequest, "定不下节点的公网 IPv4，CF 同步用不了：请在「网关公网 IP」里手填 IPv4 再同步")
		}
		return
	}

	rec, err := cli.UpsertARecord(r.Context(), zoneID, fqdn, ip, settingsCFTTL(s))
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}

	now := time.Now().Unix()
	prof.Domain = fqdn
	prof.CFZoneID = zoneID
	prof.CFZoneName = zoneName
	prof.CFRecordIP = rec.Content
	prof.CFRecordSyncedAt = now
	prof.CFRecordIPSource = ipSource
	prof.CFRecordIPHost = ipHost
	cfg.Profiles[0] = prof
	out, err := json.Marshal(cfg)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := db.SetCellgwConfig(s.DB, id, enabled, string(out)); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.Hub.pushCellgwConfig(id)
	if u != nil {
		db.WriteAudit(s.DB, u.ID, "cellgw.cf_sync", fqdn, rec.Content)
	}
	jsonOK(w, map[string]any{
		"ok":           true,
		"domain":       fqdn,
		"record":       rec,
		"ip":           rec.Content,
		"ip_source":    ipSource,
		"ip_host":      ipHost,
		"ip_source_cn": cellgwIPSourceCN(ipSource, ipHost),
		"synced_at":    now,
	})
}
