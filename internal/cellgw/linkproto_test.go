package cellgw

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// Protocol-matrix tests for the sing-box outbound generator
// (v0.25.2: full protocol via sing-box). Each case renders the whole
// sing-box config and asserts the outbound's load-bearing fields.

func genOutbound(t *testing.T, link string) map[string]any {
	t.Helper()
	raw, err := SingBoxConfigJSON(link, "127.0.0.1:16080")
	if err != nil {
		t.Fatalf("SingBoxConfigJSON(%q): %v", link, err)
	}
	var cfg struct {
		Outbounds []map[string]any `json:"outbounds"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Outbounds) != 1 {
		t.Fatalf("want exactly 1 outbound, got %d", len(cfg.Outbounds))
	}
	return cfg.Outbounds[0]
}

func field(t *testing.T, m map[string]any, key string) any {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing field %q in %v", key, m)
	}
	return v
}

func sub(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("field %q is %T, want object in %v", key, m[key], m)
	}
	return v
}

func TestMatrixSSWithPlugin(t *testing.T) {
	ob := genOutbound(t, "ss://YWVzLTI1Ni1nY206cGFzc3dvcmQ@203.0.113.20:8388?plugin=obfs-local%3Bobfs%3Dhttp%3Bobfs-host%3Dcdn.example.com#x")
	if ob["type"] != "shadowsocks" || ob["method"] != "aes-256-gcm" || ob["password"] != "password" {
		t.Fatalf("ss outbound = %v", ob)
	}
	if ob["plugin"] != "obfs-local" || ob["plugin_opts"] != "obfs=http;obfs-host=cdn.example.com" {
		t.Fatalf("plugin fields = %v", ob)
	}
}

func TestMatrixVLESSReality(t *testing.T) {
	link := "vless://11111111-2222-3333-4444-555555555555@203.0.113.30:443?encryption=none&security=reality&sni=www.example.com&fp=chrome&pbk=PUBKEYBASE64&sid=ab12&flow=xtls-rprx-vision&type=tcp#r"
	ob := genOutbound(t, link)
	if ob["type"] != "vless" || ob["uuid"] != "11111111-2222-3333-4444-555555555555" || ob["flow"] != "xtls-rprx-vision" {
		t.Fatalf("vless outbound = %v", ob)
	}
	tls := sub(t, ob, "tls")
	if tls["enabled"] != true || tls["server_name"] != "www.example.com" {
		t.Fatalf("tls = %v", tls)
	}
	reality := sub(t, tls, "reality")
	if reality["public_key"] != "PUBKEYBASE64" || reality["short_id"] != "ab12" {
		t.Fatalf("reality = %v", reality)
	}
	utls := sub(t, tls, "utls")
	if utls["fingerprint"] != "chrome" {
		t.Fatalf("utls = %v", utls)
	}
}

func TestMatrixVLESSWebSocketTLS(t *testing.T) {
	link := "vless://11111111-2222-3333-4444-555555555555@203.0.113.31:443?security=tls&sni=s.example.com&type=ws&host=cdn.example.com&path=%2Fws%3Fed%3D2048#w"
	ob := genOutbound(t, link)
	tr := sub(t, ob, "transport")
	if tr["type"] != "ws" || tr["path"] != "/ws" || tr["max_early_data"] != float64(2048) {
		t.Fatalf("transport = %v", tr)
	}
	hdr := sub(t, tr, "headers")
	if hdr["Host"] != "cdn.example.com" {
		t.Fatalf("ws headers = %v", hdr)
	}
}

func TestMatrixVMessWS(t *testing.T) {
	body := map[string]any{
		"v": "2", "ps": "vm", "add": "203.0.113.32", "port": "443",
		"id": "11111111-2222-3333-4444-555555555555", "aid": "0", "scy": "auto",
		"net": "ws", "type": "none", "host": "cdn.example.com", "path": "/ray",
		"tls": "tls", "sni": "s.example.com", "alpn": "h2,http/1.1", "fp": "chrome",
	}
	raw, _ := json.Marshal(body)
	link := "vmess://" + base64.StdEncoding.EncodeToString(raw)
	ob := genOutbound(t, link)
	if ob["type"] != "vmess" || ob["server"] != "203.0.113.32" || ob["server_port"] != float64(443) {
		t.Fatalf("vmess outbound = %v", ob)
	}
	tr := sub(t, ob, "transport")
	if tr["type"] != "ws" || tr["path"] != "/ray" {
		t.Fatalf("transport = %v", tr)
	}
	tls := sub(t, ob, "tls")
	if tls["server_name"] != "s.example.com" {
		t.Fatalf("tls = %v", tls)
	}
	if alpn, _ := tls["alpn"].([]any); len(alpn) != 2 {
		t.Fatalf("alpn = %v", tls["alpn"])
	}
}

func TestMatrixTrojan(t *testing.T) {
	ob := genOutbound(t, "trojan://secretpw@203.0.113.33:443?sni=t.example.com&alpn=h2#t")
	if ob["type"] != "trojan" || ob["password"] != "secretpw" {
		t.Fatalf("trojan outbound = %v", ob)
	}
	tls := sub(t, ob, "tls")
	if tls["server_name"] != "t.example.com" || tls["enabled"] != true {
		t.Fatalf("tls = %v", tls)
	}
}

func TestMatrixHysteria2(t *testing.T) {
	ob := genOutbound(t, "hysteria2://authpass@203.0.113.34:443?sni=h.example.com&insecure=1&obfs=salamander&obfs-password=obfspw&upmbps=50&downmbps=200#h")
	if ob["type"] != "hysteria2" || ob["password"] != "authpass" || ob["up_mbps"] != float64(50) || ob["down_mbps"] != float64(200) {
		t.Fatalf("hy2 outbound = %v", ob)
	}
	obfs := sub(t, ob, "obfs")
	if obfs["type"] != "salamander" || obfs["password"] != "obfspw" {
		t.Fatalf("obfs = %v", obfs)
	}
	tls := sub(t, ob, "tls")
	if tls["insecure"] != true {
		t.Fatalf("tls = %v", tls)
	}
	// hy2:// alias parses identically.
	ob2 := genOutbound(t, "hy2://authpass@203.0.113.34:443#h")
	if ob2["type"] != "hysteria2" {
		t.Fatalf("hy2 alias outbound = %v", ob2)
	}
}

func TestMatrixTUIC(t *testing.T) {
	ob := genOutbound(t, "tuic://11111111-2222-3333-4444-555555555555:tuicpw@203.0.113.35:443?congestion_control=bbr&udp_relay_mode=native&sni=u.example.com&alpn=h3#u")
	if ob["type"] != "tuic" || ob["uuid"] != "11111111-2222-3333-4444-555555555555" || ob["password"] != "tuicpw" {
		t.Fatalf("tuic outbound = %v", ob)
	}
	if ob["congestion_control"] != "bbr" || ob["udp_relay_mode"] != "native" {
		t.Fatalf("tuic fields = %v", ob)
	}
	tls := sub(t, ob, "tls")
	if tls["server_name"] != "u.example.com" {
		t.Fatalf("tls = %v", tls)
	}
}

func TestMatrixUnsupportedNamed(t *testing.T) {
	// Unknown transport / missing reality key must fail with the gap
	// named, never with a silently-wrong config.
	if _, err := SingBoxConfigJSON("vless://11111111-2222-3333-4444-555555555555@203.0.113.30:443?security=reality#r", "127.0.0.1:16080"); err == nil || !strings.Contains(err.Error(), "pbk") {
		t.Fatalf("reality without pbk: err = %v", err)
	}
	if _, err := SingBoxConfigJSON("vless://11111111-2222-3333-4444-555555555555@203.0.113.30:443?type=splithttp#r", "127.0.0.1:16080"); err == nil || !strings.Contains(err.Error(), "xhttp") {
		t.Fatalf("splithttp: err = %v", err)
	}
	if _, err := SingBoxConfigJSON("snell://psk@203.0.113.30:443", "127.0.0.1:16080"); err == nil {
		t.Fatal("snell must be refused (sing-box has no snell outbound)")
	}
}
