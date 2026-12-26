package cellgw

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// ExitDialer dials target addresses for taken-over connections. The
// takeover proxy only ever calls it with a validated public target.
type ExitDialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	// Kind reports which exit this is ("direct" / "chain" / "singbox"),
	// for status display.
	Kind() string
}

// directDialer dials from this node.
type directDialer struct{ d net.Dialer }

func NewDirectDialer() ExitDialer {
	return &directDialer{d: net.Dialer{Timeout: 15 * time.Second}}
}

func (d *directDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.d.DialContext(ctx, network, addr)
}
func (d *directDialer) Kind() string { return ExitDirect }

// socksDialer dials through a SOCKS5 endpoint. It backs ExitChain (the
// endpoint fronts a kids relay chain) and ExitSingBox (the endpoint is
// the supervised sing-box's loopback SOCKS inbound).
type socksDialer struct {
	kind  string
	proxy proxy.Dialer
}

func NewSocksDialer(kind, socksAddr string) (ExitDialer, error) {
	d, err := proxy.SOCKS5("tcp", socksAddr, nil, &net.Dialer{Timeout: 15 * time.Second})
	if err != nil {
		return nil, err
	}
	return &socksDialer{kind: kind, proxy: d}, nil
}

func (s *socksDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if cd, ok := s.proxy.(proxy.ContextDialer); ok {
		return cd.DialContext(ctx, network, addr)
	}
	return s.proxy.Dial(network, addr)
}
func (s *socksDialer) Kind() string { return s.kind }

// --- sing-box outbound (design §4) -------------------------------------
//
// cellgw does not embed sing-box (its module graph dwarfs this whole
// panel). Instead the agent supervises a sing-box binary as a second
// child: cellgw generates its config — a loopback-only SOCKS inbound
// plus the operator's node as the outbound — and dials through it.
// If no sing-box binary is installed, the supervisor reports that
// plainly and the gateway runs on the fallback exit; nothing pretends.

// SingBoxExit manages the sing-box child for one profile.
type SingBoxExit struct {
	BinaryPath string // resolved sing-box binary; "" = not installed
	ConfigPath string // generated config file
	SocksAddr  string // loopback SOCKS inbound sing-box will listen on
	sup        *Supervisor
}

// Liveness reports the supervisor's current view of the sing-box
// process (v0.25.10). Before this accessor existed the supervisor's
// Running/Restarts/LastExit had NO callers: the status report's
// sing-box state was the value buildExit guessed at startup, so a
// crash-looping sing-box displayed as "running" indefinitely.
func (x *SingBoxExit) Liveness() (running bool, restarts int, lastExit string) {
	if x == nil || x.sup == nil {
		return false, 0, ""
	}
	return x.sup.Running(), x.sup.Restarts(), x.sup.LastExit()
}

// LogTail returns sing-box's own most recent output lines
// (v0.25.11). When a vless dial fails, the SOCKS client only ever
// sees "general SOCKS server failure"; the actual reason — landing
// unreachable, REALITY handshake rejected, timeout — is written by
// sing-box to its own stderr, which this surfaces into the status
// report so the panel can show it next to the liveness line.
func (x *SingBoxExit) LogTail() []string {
	if x == nil || x.sup == nil {
		return nil
	}
	return x.sup.LogTail()
}

// LastExitTail returns the preserved final output lines of the most
// recent sing-box exit (v0.25.12) — the FATAL that killed it, kept
// apart from the live tail so the restarted process's output cannot
// wash it away before the operator reads it.
func (x *SingBoxExit) LastExitTail() []string {
	if x == nil || x.sup == nil {
		return nil
	}
	return x.sup.LastExitTail()
}

// SingBoxConfigJSON renders the sing-box config for a share link.
// Supported links: ss:// (SIP002), vmess://, vless:// (incl.
// REALITY), trojan://, hysteria2:// / hy2://, tuic://, socks5://,
// http(s):// proxy links, or a raw sing-box outbound JSON object
// (starts with '{'). Conversion lives in exit.go (ss/socks/http) and
// linkproto.go (the rest); anything not faithfully expressible fails
// with a message naming the gap.
func SingBoxConfigJSON(link, socksAddr string) ([]byte, error) {
	outbound, err := outboundFromLink(link)
	if err != nil {
		return nil, err
	}
	host, portStr, err := net.SplitHostPort(socksAddr)
	if err != nil {
		return nil, fmt.Errorf("singbox socks addr: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, fmt.Errorf("singbox socks addr: %w", err)
	}
	cfg := map[string]any{
		"log": map[string]any{"level": "warn"},
		"inbounds": []any{
			map[string]any{
				"type":        "socks",
				"tag":         "in",
				"listen":      host,
				"listen_port": port,
			},
		},
		"outbounds": []any{outbound},
	}
	return json.MarshalIndent(cfg, "", "  ")
}

// exitServerHost extracts the server host from a node link or a raw
// sing-box outbound JSON (audit A5). Raw JSON without a usable server
// field is rejected: it used to pass through verbatim, so any server
// (or detour target) could be smuggled past every other check.
func exitServerHost(link string) (string, error) {
	link = strings.TrimSpace(link)
	if strings.HasPrefix(link, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(link), &m); err != nil {
			return "", fmt.Errorf("singbox outbound json: %w", err)
		}
		srv, _ := m["server"].(string)
		if srv == "" {
			return "", fmt.Errorf("singbox outbound json: 缺少 server 字段，无法校验出口服务器地址")
		}
		return srv, nil
	}
	u, err := url.Parse(link)
	if err != nil {
		return "", fmt.Errorf("node link: %w", err)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("node link: 缺少服务器地址")
	}
	return u.Hostname(), nil
}

// exitIPBlocked is the blocked-range predicate for exit servers
// (a test seam in the codebase's usual style: the native round-trip
// tests run a real server on loopback and relax it; production
// always uses IsBlockedTargetIP).
var exitIPBlocked = IsBlockedTargetIP

// guardExitServer validates an exit server host (audit A5): a literal
// IP must not be in a blocked range; a hostname must resolve and ALL
// its answers must be public — the same fail-closed rule the rest of
// the panel's guards use. It runs in buildExit, so hand-written node
// configs are covered too, not just panel-saved ones. The chain exit
// kind is exempt by design (its SOCKS entry may be 127.0.0.1 on the
// same node) and never passes through here.
func guardExitServer(host string) error {
	if ip := net.ParseIP(host); ip != nil {
		if exitIPBlocked(ip) {
			return fmt.Errorf("出口服务器 %s 在禁止的地址段（回环/内网/元数据等），已拒绝", host)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIP(context.Background(), "ip", host)
	if err != nil {
		return fmt.Errorf("出口服务器 %s 解析失败: %w", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("出口服务器 %s 没有解析结果", host)
	}
	for _, ip := range ips {
		if exitIPBlocked(ip) {
			return fmt.Errorf("出口服务器 %s 解析到禁止的地址 %s，已拒绝", host, ip)
		}
	}
	return nil
}

// dialGuardedExitServer resolves an exit server host, drops blocked
// answers, and dials a verified IP literal (audit A5) — the native
// dialers' equivalent of the takeover proxy's ResolveDialTarget, so
// a name that flips into a blocked range between build and dial is
// still refused at dial time.
func dialGuardedExitServer(ctx context.Context, host string, port int) (net.Conn, error) {
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		if exitIPBlocked(ip) {
			return nil, fmt.Errorf("出口服务器 %s 在禁止的地址段，已拒绝拨号", host)
		}
		ips = []net.IP{ip}
	} else {
		resolved, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range resolved {
			if !exitIPBlocked(ip) {
				ips = append(ips, ip)
			}
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("出口服务器 %s 没有可用的公网解析结果", host)
		}
	}
	nd := net.Dialer{Timeout: 15 * time.Second}
	var lastErr error
	for _, ip := range ips {
		conn, err := nd.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func outboundFromLink(link string) (map[string]any, error) {
	link = strings.TrimSpace(link)
	if strings.HasPrefix(link, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(link), &m); err != nil {
			return nil, fmt.Errorf("singbox outbound json: %w", err)
		}
		if srv, _ := m["server"].(string); srv == "" {
			return nil, fmt.Errorf("singbox outbound json: 缺少 server 字段，无法校验出口服务器地址")
		}
		return m, nil
	}
	if strings.HasPrefix(link, "vmess://") {
		return vmessOutbound(link)
	}
	u, err := url.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("node link: %w", err)
	}
	switch u.Scheme {
	case "ss":
		return ssOutbound(u)
	case "vless":
		return vlessOutbound(u)
	case "trojan":
		return trojanOutbound(u)
	case "hysteria2", "hy2":
		return hysteria2Outbound(u)
	case "tuic":
		return tuicOutbound(u)
	case "socks5", "socks":
		ob := map[string]any{"type": "socks", "tag": "out", "server": u.Hostname(), "version": "5"}
		if p := u.Port(); p != "" {
			n, _ := strconv.Atoi(p)
			ob["server_port"] = n
		}
		if u.User != nil {
			ob["username"] = u.User.Username()
			if pw, ok := u.User.Password(); ok {
				ob["password"] = pw
			}
		}
		return ob, nil
	case "http", "https":
		ob := map[string]any{"type": "http", "tag": "out", "server": u.Hostname()}
		if p := u.Port(); p != "" {
			n, _ := strconv.Atoi(p)
			ob["server_port"] = n
		}
		if u.User != nil {
			ob["username"] = u.User.Username()
			if pw, ok := u.User.Password(); ok {
				ob["password"] = pw
			}
		}
		return ob, nil
	default:
		return nil, fmt.Errorf("node link scheme %q is not supported (supported: ss, vmess, vless, trojan, hysteria2/hy2, tuic, socks5, http proxy links, or a raw sing-box outbound JSON)", u.Scheme)
	}
}

// ssLink is a parsed SIP002 ss:// link, shared by the sing-box
// outbound generator and the native fallback dialer.
type ssLink struct {
	Method   string
	Password string
	Host     string
	Port     int
	Plugin   string // raw SIP002 plugin value ("name;opt;opt"), "" if none
}

// parseSSLink parses a SIP002 ss:// link:
// ss://base64(method:password)@host:port#name, or the legacy
// ss://base64(method:password@host:port)#name form.
func parseSSLink(u *url.URL) (ssLink, error) {
	var out ssLink
	var method, password, hostport string
	if u.User != nil {
		// userinfo may itself be base64(method:password)
		ui := u.User.String()
		if dec, err := b64decode(ui); err == nil && strings.Contains(dec, ":") {
			method, password, _ = strings.Cut(dec, ":")
		} else {
			method = u.User.Username()
			password, _ = u.User.Password()
		}
		hostport = u.Host
	} else {
		dec, err := b64decode(u.Host)
		if err != nil {
			return out, fmt.Errorf("ss link: %w", err)
		}
		cred, hp, ok := strings.Cut(dec, "@")
		if !ok {
			return out, fmt.Errorf("ss link: missing @ in decoded body")
		}
		method, password, _ = strings.Cut(cred, ":")
		hostport = hp
	}
	host, portStr, err := net.SplitHostPort(hostport)
	if err != nil {
		return out, fmt.Errorf("ss link host: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return out, fmt.Errorf("ss link port: %w", err)
	}
	if method == "" || host == "" {
		return out, fmt.Errorf("ss link: method/host empty")
	}
	out = ssLink{Method: method, Password: password, Host: host, Port: port}
	if u.RawQuery != "" {
		if q, err := url.ParseQuery(u.RawQuery); err == nil {
			out.Plugin = q.Get("plugin")
		}
	}
	return out, nil
}

func ssOutbound(u *url.URL) (map[string]any, error) {
	l, err := parseSSLink(u)
	if err != nil {
		return nil, err
	}
	ob := map[string]any{
		"type":        "shadowsocks",
		"tag":         "out",
		"server":      l.Host,
		"server_port": l.Port,
		"method":      l.Method,
		"password":    l.Password,
	}
	if l.Plugin != "" {
		name, opts, _ := strings.Cut(l.Plugin, ";")
		ob["plugin"] = name
		if opts != "" {
			ob["plugin_opts"] = opts
		}
	}
	return ob, nil
}

func b64decode(s string) (string, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{
		base64.URLEncoding, base64.StdEncoding,
		base64.RawURLEncoding, base64.RawStdEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return string(b), nil
		}
	}
	return "", fmt.Errorf("invalid base64")
}
