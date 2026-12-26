package server

import (
	"fmt"
	"net"
	"strings"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// --- Gateway "auto" IPv4 resolution (v0.25.3 root-cause fix) ------------
//
// The gateway's public IPv4 has three legitimate sources, and until
// v0.25.3 the code conflated two of them: a node's RelayHost is an
// ADDRESS OR A DOMAIN by design (see cmd/nft-agent --relay-host:
// "IPv4 地址/域名"; db.Node: "RelayHost should be a stable domain;
// BackendIP is the A-record value"), but the save path copied
// RelayHost verbatim into the validation copy of GatewayIP, so a
// perfectly legal "leave it blank = auto" save was rejected with
// `gateway_ip "<the node's own relay domain>" is not an IPv4 address`
// — the domain the admin saw in the error was one the program itself
// had put there. Every consumer of the auto value now goes through
// resolveCellgwGatewayIP, which only ever returns a real IPv4 (or ""
// when no source yields one) plus where it came from.

// Source labels for resolveCellgwGatewayIP, persisted on the profile
// after a CF sync and shown on the card.
const (
	cellgwIPSourceManual   = "manual"   // 手填：profile 的 GatewayIP
	cellgwIPSourceNode     = "node"     // 节点上报 IP：RelayHost 字面 IP 或 BackendIP
	cellgwIPSourceResolved = "resolved" // 由域名解析：RelayHost 域名 DNS 解析出的 A 记录
)

// resolveCellgwGatewayIP finds the node's effective gateway IPv4.
// manual is the profile's hand-filled GatewayIP ("" = auto). Returns
// (ip, source, sourceHost); sourceHost is only set for "resolved"
// (the domain that was resolved). ip is "" when no source produces
// an IPv4 — callers decide what that means (save validation leaves
// the field empty and lets the agent resolve at launch; CF sync
// refuses with an operator-readable error). A non-empty manual value
// that is not IPv4 also yields "" here: it is the caller's own
// validation error to report, never something to silently replace.
func resolveCellgwGatewayIP(node *db.Node, manual string) (string, string, string) {
	if v := strings.TrimSpace(manual); v != "" {
		if ip := net.ParseIP(v); ip != nil && ip.To4() != nil {
			return ip.To4().String(), cellgwIPSourceManual, ""
		}
		return "", "", ""
	}
	if node == nil {
		return "", "", ""
	}
	if v := strings.TrimSpace(node.RelayHost); v != "" {
		if ip := net.ParseIP(v); ip != nil && ip.To4() != nil {
			return ip.To4().String(), cellgwIPSourceNode, ""
		}
	}
	// BackendIP is the A-record value maintained for the relay domain
	// (the node's own CF sync) — authoritative when present.
	if v := strings.TrimSpace(node.BackendIP); v != "" {
		if ip := net.ParseIP(v); ip != nil && ip.To4() != nil {
			return ip.To4().String(), cellgwIPSourceNode, ""
		}
	}
	// RelayHost is a domain: resolve it and take its A record.
	if v := strings.TrimSpace(node.RelayHost); v != "" {
		if ip := cellgw.ParseGatewayIP(v); ip != "" {
			return ip, cellgwIPSourceResolved, v
		}
	}
	return "", "", ""
}

// fillCellgwGatewayIPs stamps the effective gateway IPv4 onto a
// document that is ABOUT to be pushed to the agent (the formal config
// push and the precheck probe share this). The stored document keeps
// GatewayIP empty ("auto"); the server is the only side holding all
// four resolution sources — in particular BackendIP, which the agent
// has no access to — so the fill must happen here, on the pushed
// copy, or a node whose IP lives only in BackendIP runs its gateway
// with an empty GatewayIP (foreign names then have nothing to answer
// with) and the agent-side port precheck reports that gap as a port
// conflict (v0.25.6 root cause). A hand-filled GatewayIP is kept and
// stamped "manual"; an unresolvable profile keeps the field empty
// and the agent's own fallback (its declared relay host) still gets
// its chance.
func fillCellgwGatewayIPs(node *db.Node, cfg *cellgw.NodeConfig) {
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		if v := strings.TrimSpace(p.GatewayIP); v != "" {
			if ip := net.ParseIP(v); ip != nil && ip.To4() != nil {
				p.GatewayIP = ip.To4().String()
				if p.GatewayIPSource == "" {
					p.GatewayIPSource = cellgwIPSourceManual
				}
				continue
			}
			// A non-empty value that is NOT a bare IPv4 is legacy
			// residue — the pre-v0.25.3 save path itself once copied
			// the relay DOMAIN into this field. Keeping it verbatim
			// (the old behaviour) pushes a hostname into the child's
			// nft rules (apply fails) and its DNS engine (ParseIP →
			// nil → every foreign answer SERVFAILs). A re-save would
			// be rejected by validation, but a bare re-push never
			// re-validates — so discard the residue here and fall
			// through to auto-resolution (v0.25.10).
			p.GatewayIP = ""
			p.GatewayIPSource = ""
			p.GatewayIPSourceHost = ""
		}
		if ip, source, host := resolveCellgwGatewayIP(node, ""); ip != "" {
			p.GatewayIP = ip
			p.GatewayIPSource = source
			p.GatewayIPSourceHost = host
		}
	}
}

// cellgwIPSourceCN renders a source label for the card / messages.
func cellgwIPSourceCN(source, host string) string {
	switch source {
	case cellgwIPSourceManual:
		return "手填"
	case cellgwIPSourceNode:
		return "节点上报 IP"
	case cellgwIPSourceResolved:
		if host != "" {
			return fmt.Sprintf("由域名 %s 解析", host)
		}
		return "由域名解析"
	}
	return source
}

// cellgwLinkErrorCN maps the link parser's (English, developer-facing)
// errors to a short operator-facing Chinese explanation for the most
// common failure shapes. The raw error stays in server logs; the
// panel only ever shows this mapping.
func cellgwLinkErrorCN(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(msg, "xhttp"):
		return "该链接用的传输方式（xhttp）需要 sing-box 1.13 以上，当前分发的版本不支持"
	case strings.Contains(lower, "has no server host"):
		return "链接里没有服务器地址，请检查是否粘贴完整"
	case strings.Contains(lower, "has no server port"):
		return "链接里没有端口，请检查是否粘贴完整"
	case strings.Contains(lower, "port") && strings.Contains(lower, "invalid"):
		return "链接里的端口不对"
	case strings.Contains(lower, "uuid"):
		return "链接里的 UUID 缺失或格式不对"
	case strings.Contains(lower, "password missing"), strings.Contains(lower, "auth password missing"):
		return "链接里缺少密码"
	case strings.Contains(lower, "needs pbk"):
		return "REALITY 链接缺少公钥参数（pbk），请从完整的 vless 链接重新复制"
	case strings.Contains(lower, "scheme") && strings.Contains(lower, "not supported"):
		return "这种链接协议暂不支持（支持 ss / vmess / vless / trojan / hysteria2 / tuic / socks）"
	case strings.Contains(lower, "not supported"):
		return "链接里的协议或传输方式暂不支持"
	case strings.Contains(lower, "singbox outbound json"):
		return "链接内容不是合法的 JSON，请检查粘贴是否完整"
	default:
		return "链接格式不正确，请检查是否粘贴完整、链接是否过期"
	}
}
