package cellgw

import (
	"context"
	"encoding/base64"
	"net"
	"strings"
	"testing"
	"time"
)

func TestAssocCacheUniqueAmbiguousExpired(t *testing.T) {
	c := newAssocCache(120*time.Second, 16)
	ip := net.ParseIP("100.64.1.2")

	if _, unique := c.Lookup(ip); unique {
		t.Fatal("empty cache must not be unique")
	}
	c.Record(ip, "only.example")
	if dom, unique := c.Lookup(ip); !unique || dom != "only.example" {
		t.Fatalf("single record: got %q,%v", dom, unique)
	}
	c.Record(ip, "second.example")
	if _, unique := c.Lookup(ip); unique {
		t.Fatal("two fresh domains must be ambiguous (refuse)")
	}
	// Expire everything: move the clock past the window.
	c.now = func() time.Time { return time.Now().Add(121 * time.Second) }
	if _, unique := c.Lookup(ip); unique {
		t.Fatal("expired entries must not be unique")
	}
}

func TestValidateTargetRejectsPrivate(t *testing.T) {
	mk := func(ips ...string) *Engine {
		answers := map[string][]net.IP{}
		var parsed []net.IP
		for _, s := range ips {
			parsed = append(parsed, net.ParseIP(s))
		}
		answers["target.example"] = parsed
		cfg := DefaultProfile()
		cfg.Domain = "gw.example.com"
		cfg.GatewayIP = "203.0.113.7"
		cfg.ClientCIDRs = []string{"100.64.0.0/10"}
		cfg.CertFile, cfg.KeyFile = "x", "y"
		return NewEngine(cfg, RuleSets{}, &fakeResolver{answers: map[string][]net.IP{}}, &fakeResolver{answers: answers})
	}
	ctx := context.Background()
	if err := ValidateTarget(ctx, mk("192.168.1.1"), "target.example"); err == nil {
		t.Fatal("private target must be refused")
	}
	if err := ValidateTarget(ctx, mk("169.254.169.254"), "target.example"); err == nil {
		t.Fatal("metadata target must be refused")
	}
	if err := ValidateTarget(ctx, mk("93.184.216.34"), "target.example"); err != nil {
		t.Fatalf("public target must pass: %v", err)
	}
	if err := ValidateTarget(ctx, mk(), "127.0.0.1"); err == nil {
		t.Fatal("loopback literal must be refused")
	}
	if err := ValidateTarget(ctx, mk(), "10.0.0.5"); err == nil {
		t.Fatal("private literal must be refused")
	}
}

func TestRenderRulesSnapshot(t *testing.T) {
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.ClientCIDRs = []string{"100.64.0.0/10", "10.0.0.0/8"}
	cfg.CertFile, cfg.KeyFile = "x", "y"
	out, err := RenderRules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"table inet cellgw {",
		"ip saddr { 10.0.0.0/8, 100.64.0.0/10 } tcp dport 853 accept",
		"tcp dport 853 drop",
		// S2: redirected flows are recognised by their conntrack mark,
		// not by iifname (redirected packets keep the physical NIC).
		"ct mark 0xce110000 tcp dport 15001 accept",
		"iifname \"lo\" tcp dport 15001 accept",
		// M1: strictly before the forwarding dstnat chain (-100).
		"type nat hook prerouting priority -110; policy accept;",
		// S2: the redirect must exclude the DoT port as well as the
		// takeover port, and stamp the mark before redirecting.
		// v0.25.12: the protected set (default SSH 22) joins the
		// exclusions — the node's own services are never taken over.
		"ip saddr { 10.0.0.0/8, 100.64.0.0/10 } ip daddr 203.0.113.7 tcp dport != { 22, 853, 15001 } meta mark set 0xce110000 ct mark set meta mark redirect to :15001",
		"ip daddr 203.0.113.7 udp dport 443 drop",
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("rules missing %q\n--- got ---\n%s", w, out)
		}
	}
	// Determinism: rendering twice gives identical output.
	out2, _ := RenderRules(cfg)
	if out != out2 {
		t.Fatal("RenderRules is not deterministic")
	}
}

func TestCheckConflicts(t *testing.T) {
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.CertFile, cfg.KeyFile = "x", "y"

	blocking, warnings := CheckConflicts(cfg, map[int]string{853: "forward rule #12"})
	if len(blocking) != 1 || blocking[0].Port != 853 {
		t.Fatalf("853 in use must block: %+v", blocking)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}

	blocking, warnings = CheckConflicts(cfg, map[int]string{443: "forward rule #9", 15001: "forward rule #3"})
	if len(blocking) != 1 || blocking[0].Port != 15001 {
		t.Fatalf("takeover port in use must block: %+v", blocking)
	}
	if len(warnings) != 1 || warnings[0].Port != 443 {
		t.Fatalf("443 forward must warn only: %+v", warnings)
	}

	blocking, _ = CheckConflicts(cfg, map[int]string{})
	if len(blocking) != 0 {
		t.Fatalf("clean machine must not block: %+v", blocking)
	}
}

func TestSSOutboundFromLink(t *testing.T) {
	// SIP002: ss://base64(aes-256-gcm:secret)@1.2.3.4:8388#node
	cred := "aes-256-gcm:secret"
	link := "ss://" + b64url(cred) + "@1.2.3.4:8388#node"
	ob, err := outboundFromLink(link)
	if err != nil {
		t.Fatal(err)
	}
	if ob["type"] != "shadowsocks" || ob["server"] != "1.2.3.4" || ob["server_port"] != 8388 ||
		ob["method"] != "aes-256-gcm" || ob["password"] != "secret" {
		t.Fatalf("bad ss outbound: %+v", ob)
	}
	cfgJSON, err := SingBoxConfigJSON(link, "127.0.0.1:16080")
	if err != nil {
		t.Fatal(err)
	}
	s := string(cfgJSON)
	for _, want := range []string{`"type": "socks"`, `"listen": "127.0.0.1"`, `"listen_port": 16080`, `"type": "shadowsocks"`} {
		if !strings.Contains(s, want) {
			t.Errorf("sing-box config missing %s\n%s", want, s)
		}
	}
	// v0.25.2: vless is supported via sing-box; a garbage UUID must
	// still be refused at generation time, and a protocol sing-box
	// does not have (snell) must error rather than silently pass.
	if _, err := outboundFromLink("vless://x@y:443"); err == nil {
		t.Fatal("vless with a non-UUID id must error")
	}
	if _, err := outboundFromLink("snell://psk@1.2.3.4:443"); err == nil {
		t.Fatal("unsupported scheme must error, not silently pass")
	}
}

func b64url(s string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}
