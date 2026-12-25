package cellgw

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Full-protocol share-link → sing-box outbound conversion.
//
// v0.25.0's generator only understood ss/socks/http links; everything
// else was refused even though the exit runs through sing-box, which
// speaks far more. This file adds the mainstream protocols — vmess,
// vless (incl. REALITY), trojan, hysteria2, tuic — following the
// de-facto link formats the subscription ecosystem emits. Anything we
// cannot express faithfully in a sing-box outbound fails with a
// message naming what is missing instead of producing a subtly wrong
// config (design rule: no silent degradation).

// linkScheme returns the scheme of a share link ("ss", "vless", …),
// or "" when it is not a URL (raw sing-box outbound JSON).
func linkScheme(link string) string {
	link = strings.TrimSpace(link)
	if strings.HasPrefix(link, "{") {
		return "json"
	}
	if i := strings.Index(link, "://"); i > 0 {
		return strings.ToLower(link[:i])
	}
	return ""
}

// tlsOutbound builds a sing-box TLS object. serverName may be empty
// (sing-box then uses the dial address). reality, when non-nil, is
// attached; utls is enabled when a fingerprint is given, and forced
// on for REALITY (sing-box requires uTLS there).
func tlsOutbound(serverName string, insecure bool, alpn []string, fingerprint string, reality map[string]any) map[string]any {
	t := map[string]any{"enabled": true}
	if serverName != "" {
		t["server_name"] = serverName
	}
	if insecure {
		t["insecure"] = true
	}
	if len(alpn) > 0 {
		t["alpn"] = alpn
	}
	if reality != nil {
		t["reality"] = reality
		if fingerprint == "" {
			fingerprint = "chrome"
		}
	}
	if fingerprint != "" {
		t["utls"] = map[string]any{"enabled": true, "fingerprint": fingerprint}
	}
	return t
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func truthy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// transportOutbound maps the ecosystem's transport names onto
// sing-box transport objects. host/path/serviceName come from the
// link's transport-specific fields.
func transportOutbound(kind, host, path, serviceName string) (map[string]any, error) {
	switch strings.ToLower(kind) {
	case "", "tcp", "raw":
		return nil, nil
	case "ws":
		t := map[string]any{"type": "ws"}
		if path != "" {
			// WS links smuggle early-data settings in the path query:
			// /path?ed=2048 → max_early_data + Sec-WebSocket-Protocol.
			if i := strings.Index(path, "?"); i >= 0 {
				q, _ := url.ParseQuery(path[i+1:])
				if ed := q.Get("ed"); ed != "" {
					if n, err := strconv.Atoi(ed); err == nil {
						t["max_early_data"] = n
						t["early_data_header_name"] = "Sec-WebSocket-Protocol"
					}
				}
				path = path[:i]
			}
			t["path"] = path
		}
		if host != "" {
			t["headers"] = map[string]any{"Host": host}
		}
		return t, nil
	case "grpc":
		t := map[string]any{"type": "grpc"}
		if serviceName != "" {
			t["service_name"] = serviceName
		}
		return t, nil
	case "http":
		t := map[string]any{"type": "http"}
		if hosts := splitCSV(host); len(hosts) > 0 {
			t["host"] = hosts
		}
		if path != "" {
			t["path"] = path
		}
		return t, nil
	case "httpupgrade":
		t := map[string]any{"type": "httpupgrade"}
		if host != "" {
			t["host"] = host
		}
		if path != "" {
			t["path"] = path
		}
		return t, nil
	case "splithttp", "xhttp":
		return nil, fmt.Errorf("transport %q needs sing-box's xhttp support (≥1.13); the distributed sing-box does not provide it yet", kind)
	default:
		return nil, fmt.Errorf("transport %q is not supported", kind)
	}
}

func serverPort(u *url.URL) (string, int, error) {
	host := u.Hostname()
	if host == "" {
		return "", 0, fmt.Errorf("link has no server host")
	}
	p := u.Port()
	if p == "" {
		return "", 0, fmt.Errorf("link has no server port")
	}
	n, err := strconv.Atoi(p)
	if err != nil || n <= 0 || n > 65535 {
		return "", 0, fmt.Errorf("link port %q is invalid", p)
	}
	return host, n, nil
}

// --- vmess ---------------------------------------------------------------

type vmessLink struct {
	Version  any    `json:"v"`
	Name     string `json:"ps"`
	Addr     string `json:"add"`
	Port     any    `json:"port"`
	ID       string `json:"id"`
	Aid      any    `json:"aid"`
	Security string `json:"scy"`
	Net      string `json:"net"`
	Type     string `json:"type"`
	Host     string `json:"host"`
	Path     string `json:"path"`
	TLS      string `json:"tls"`
	SNI      string `json:"sni"`
	Alpn     string `json:"alpn"`
	FP       string `json:"fp"`
	Insecure any    `json:"allowInsecure"`
}

func flexInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case string:
		i, _ := strconv.Atoi(strings.TrimSpace(n))
		return i
	}
	return 0
}

func flexBool(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return truthy(b)
	case float64:
		return b != 0
	}
	return false
}

func vmessOutbound(link string) (map[string]any, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(link, "vmess://"))
	// Some generators append ?remarks=… outside the base64 body.
	if i := strings.Index(raw, "?"); i >= 0 {
		raw = raw[:i]
	}
	decoded, err := b64decode(raw)
	if err != nil {
		return nil, fmt.Errorf("vmess link: %w", err)
	}
	var v vmessLink
	if err := json.Unmarshal([]byte(decoded), &v); err != nil {
		return nil, fmt.Errorf("vmess link json: %w", err)
	}
	port := flexInt(v.Port)
	if v.Addr == "" || port <= 0 {
		return nil, fmt.Errorf("vmess link: add/port missing")
	}
	if v.ID == "" {
		return nil, fmt.Errorf("vmess link: uuid (id) missing")
	}
	if !validUUID(v.ID) {
		return nil, fmt.Errorf("vmess link: id %q is not a UUID", v.ID)
	}
	ob := map[string]any{
		"type":        "vmess",
		"tag":         "out",
		"server":      v.Addr,
		"server_port": port,
		"uuid":        v.ID,
		"alter_id":    flexInt(v.Aid),
	}
	if v.Security != "" {
		ob["security"] = v.Security
	}
	switch strings.ToLower(v.Net) {
	case "tcp":
		if strings.EqualFold(v.Type, "http") {
			tr, err := transportOutbound("http", v.Host, v.Path, "")
			if err != nil {
				return nil, err
			}
			ob["transport"] = tr
		}
	case "ws", "grpc", "h2", "httpupgrade":
		kind := strings.ToLower(v.Net)
		if kind == "h2" {
			kind = "http"
		}
		tr, err := transportOutbound(kind, v.Host, v.Path, v.Path)
		if err != nil {
			return nil, fmt.Errorf("vmess transport: %w", err)
		}
		if tr != nil {
			ob["transport"] = tr
		}
	case "":
		// plain tcp
	default:
		return nil, fmt.Errorf("vmess transport %q is not supported (kcp/quic are not expressible)", v.Net)
	}
	if strings.EqualFold(v.TLS, "tls") {
		sni := v.SNI
		if sni == "" {
			sni = v.Host
		}
		ob["tls"] = tlsOutbound(sni, flexBool(v.Insecure), splitCSV(v.Alpn), v.FP, nil)
	}
	return ob, nil
}

// validUUID checks the canonical 8-4-4-4-12 hex shape vless, vmess
// and tuic ids must have; a garbage id would otherwise only fail
// inside sing-box at runtime with a much less clear error.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// --- vless ---------------------------------------------------------------

func vlessOutbound(u *url.URL) (map[string]any, error) {
	host, port, err := serverPort(u)
	if err != nil {
		return nil, fmt.Errorf("vless link: %w", err)
	}
	uuid := ""
	if u.User != nil {
		uuid = u.User.Username()
	}
	if uuid == "" {
		return nil, fmt.Errorf("vless link: uuid missing")
	}
	if !validUUID(uuid) {
		return nil, fmt.Errorf("vless link: id %q is not a UUID", uuid)
	}
	q := u.Query()
	if enc := q.Get("encryption"); enc != "" && enc != "none" {
		return nil, fmt.Errorf("vless link: encryption %q is not supported (only none)", enc)
	}
	ob := map[string]any{
		"type":        "vless",
		"tag":         "out",
		"server":      host,
		"server_port": port,
		"uuid":        uuid,
	}
	typ := q.Get("type")
	if typ == "" {
		typ = "tcp"
	}
	if flow := q.Get("flow"); flow != "" {
		if !strings.EqualFold(typ, "tcp") {
			return nil, fmt.Errorf("vless link: flow %q only works over tcp, not %q", flow, typ)
		}
		ob["flow"] = flow
	}
	if !strings.EqualFold(typ, "tcp") || strings.EqualFold(q.Get("headerType"), "http") {
		kind := typ
		if strings.EqualFold(typ, "tcp") {
			kind = "http" // headerType=http camouflage
		}
		tr, err := transportOutbound(kind, q.Get("host"), q.Get("path"), firstNonEmpty(q.Get("serviceName"), q.Get("path")))
		if err != nil {
			return nil, fmt.Errorf("vless transport: %w", err)
		}
		if tr != nil {
			ob["transport"] = tr
		}
	}
	switch sec := strings.ToLower(q.Get("security")); sec {
	case "", "none":
	case "tls", "reality":
		sni := firstNonEmpty(q.Get("sni"), q.Get("host"), host)
		var reality map[string]any
		if sec == "reality" {
			pbk := q.Get("pbk")
			if pbk == "" {
				return nil, fmt.Errorf("vless link: security=reality needs pbk (public key)")
			}
			reality = map[string]any{"enabled": true, "public_key": pbk}
			if sid := q.Get("sid"); sid != "" {
				reality["short_id"] = sid
			}
		}
		ob["tls"] = tlsOutbound(sni, truthy(q.Get("allowInsecure")) || truthy(q.Get("insecure")), splitCSV(q.Get("alpn")), q.Get("fp"), reality)
	default:
		return nil, fmt.Errorf("vless link: security %q is not supported", sec)
	}
	return ob, nil
}

// --- trojan --------------------------------------------------------------

func trojanOutbound(u *url.URL) (map[string]any, error) {
	host, port, err := serverPort(u)
	if err != nil {
		return nil, fmt.Errorf("trojan link: %w", err)
	}
	password := ""
	if u.User != nil {
		if pw, ok := u.User.Password(); ok {
			password = pw
		} else {
			password = u.User.Username()
		}
	}
	if password == "" {
		return nil, fmt.Errorf("trojan link: password missing")
	}
	q := u.Query()
	ob := map[string]any{
		"type":        "trojan",
		"tag":         "out",
		"server":      host,
		"server_port": port,
		"password":    password,
	}
	typ := q.Get("type")
	if typ != "" && !strings.EqualFold(typ, "tcp") {
		tr, err := transportOutbound(typ, q.Get("host"), q.Get("path"), q.Get("serviceName"))
		if err != nil {
			return nil, fmt.Errorf("trojan transport: %w", err)
		}
		if tr != nil {
			ob["transport"] = tr
		}
	}
	sni := firstNonEmpty(q.Get("sni"), q.Get("peer"), q.Get("host"), host)
	ob["tls"] = tlsOutbound(sni, truthy(q.Get("allowInsecure")) || truthy(q.Get("insecure")), splitCSV(q.Get("alpn")), q.Get("fp"), nil)
	return ob, nil
}

// --- hysteria2 -------------------------------------------------------------

func hysteria2Outbound(u *url.URL) (map[string]any, error) {
	host, port, err := serverPort(u)
	if err != nil {
		return nil, fmt.Errorf("hysteria2 link: %w", err)
	}
	password := ""
	if u.User != nil {
		password = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			password = password + ":" + pw
		}
	}
	if password == "" {
		return nil, fmt.Errorf("hysteria2 link: auth password missing")
	}
	q := u.Query()
	ob := map[string]any{
		"type":        "hysteria2",
		"tag":         "out",
		"server":      host,
		"server_port": port,
		"password":    password,
	}
	if v := q.Get("upmbps"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			ob["up_mbps"] = n
		}
	}
	if v := q.Get("downmbps"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			ob["down_mbps"] = n
		}
	}
	if obfs := q.Get("obfs"); obfs != "" {
		if !strings.EqualFold(obfs, "salamander") {
			return nil, fmt.Errorf("hysteria2 link: obfs %q is not supported by sing-box (only salamander)", obfs)
		}
		ob["obfs"] = map[string]any{"type": "salamander", "password": q.Get("obfs-password")}
	}
	sni := firstNonEmpty(q.Get("sni"), host)
	ob["tls"] = tlsOutbound(sni, truthy(q.Get("insecure")), splitCSV(q.Get("alpn")), "", nil)
	return ob, nil
}

// --- tuic ------------------------------------------------------------------

func tuicOutbound(u *url.URL) (map[string]any, error) {
	host, port, err := serverPort(u)
	if err != nil {
		return nil, fmt.Errorf("tuic link: %w", err)
	}
	var uuid, password string
	if u.User != nil {
		uuid = u.User.Username()
		password, _ = u.User.Password()
	}
	if uuid == "" || password == "" {
		return nil, fmt.Errorf("tuic link: uuid:password missing")
	}
	if !validUUID(uuid) {
		return nil, fmt.Errorf("tuic link: id %q is not a UUID", uuid)
	}
	q := u.Query()
	ob := map[string]any{
		"type":        "tuic",
		"tag":         "out",
		"server":      host,
		"server_port": port,
		"uuid":        uuid,
		"password":    password,
	}
	if cc := q.Get("congestion_control"); cc != "" {
		ob["congestion_control"] = cc
	}
	if m := q.Get("udp_relay_mode"); m != "" {
		ob["udp_relay_mode"] = m
	}
	if truthy(q.Get("fastopen")) || truthy(q.Get("zero_rtt_handshake")) {
		ob["zero_rtt_handshake"] = true
	}
	tls := tlsOutbound(firstNonEmpty(q.Get("sni"), host), truthy(q.Get("allow_insecure")) || truthy(q.Get("allowInsecure")) || truthy(q.Get("insecure")), splitCSV(q.Get("alpn")), "", nil)
	if truthy(q.Get("disable_sni")) {
		delete(tls, "server_name")
		tls["disable_sni"] = true
	}
	ob["tls"] = tls
	return ob, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// decodeB64Loose decodes base64 in std or URL flavour, padded or not.
func decodeB64Loose(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.URLEncoding, base64.StdEncoding, base64.RawURLEncoding, base64.RawStdEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, fmt.Errorf("invalid base64")
}
