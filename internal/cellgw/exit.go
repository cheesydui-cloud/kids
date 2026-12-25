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

// SingBoxConfigJSON renders the sing-box config for a share link.
// Supported links: ss:// (SIP002), socks5://, http(s):// proxy links,
// or a raw sing-box outbound JSON object (starts with '{').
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

func outboundFromLink(link string) (map[string]any, error) {
	link = strings.TrimSpace(link)
	if strings.HasPrefix(link, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(link), &m); err != nil {
			return nil, fmt.Errorf("singbox outbound json: %w", err)
		}
		return m, nil
	}
	u, err := url.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("node link: %w", err)
	}
	switch u.Scheme {
	case "ss":
		return ssOutbound(u)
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
		return nil, fmt.Errorf("node link scheme %q is not supported by the built-in config generator yet (supported: ss://, socks5://, http://, or a raw sing-box outbound JSON)", u.Scheme)
	}
}

// ssOutbound parses a SIP002 ss:// link:
// ss://base64(method:password)@host:port#name, or the legacy
// ss://base64(method:password@host:port)#name form.
func ssOutbound(u *url.URL) (map[string]any, error) {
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
			return nil, fmt.Errorf("ss link: %w", err)
		}
		cred, hp, ok := strings.Cut(dec, "@")
		if !ok {
			return nil, fmt.Errorf("ss link: missing @ in decoded body")
		}
		method, password, _ = strings.Cut(cred, ":")
		hostport = hp
	}
	host, portStr, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, fmt.Errorf("ss link host: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, fmt.Errorf("ss link port: %w", err)
	}
	if method == "" || host == "" {
		return nil, fmt.Errorf("ss link: method/host empty")
	}
	return map[string]any{
		"type":        "shadowsocks",
		"tag":         "out",
		"server":      host,
		"server_port": port,
		"method":      method,
		"password":    password,
	}, nil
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
