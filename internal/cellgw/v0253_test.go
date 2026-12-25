package cellgw

import (
	"errors"
	"net"
	"strings"
	"testing"
)

// v0.25.3: ParseGatewayIP must honour its documented contract — a
// relay host may be a domain; resolve it instead of returning "" (or,
// worse, letting callers stuff the domain into GatewayIP verbatim).

func stubLookup(t *testing.T, ips []net.IP, err error) {
	t.Helper()
	orig := LookupIPFunc
	LookupIPFunc = func(string) ([]net.IP, error) { return ips, err }
	t.Cleanup(func() { LookupIPFunc = orig })
}

func TestParseGatewayIPLiteral(t *testing.T) {
	if got := ParseGatewayIP("203.0.113.7"); got != "203.0.113.7" {
		t.Fatalf("literal: %q", got)
	}
	if got := ParseGatewayIP("  203.0.113.7  "); got != "203.0.113.7" {
		t.Fatalf("literal with spaces: %q", got)
	}
	if got := ParseGatewayIP(""); got != "" {
		t.Fatalf("empty: %q", got)
	}
	if got := ParseGatewayIP("2001:db8::1"); got != "" {
		t.Fatalf("IPv6 literal must not pass as IPv4: %q", got)
	}
}

func TestParseGatewayIPResolvesDomain(t *testing.T) {
	stubLookup(t, []net.IP{net.ParseIP("2001:db8::1"), net.ParseIP("203.0.113.9")}, nil)
	if got := ParseGatewayIP("nbb.cnodelink.com"); got != "203.0.113.9" {
		t.Fatalf("resolved: %q", got)
	}
}

func TestParseGatewayIPUnresolvable(t *testing.T) {
	stubLookup(t, nil, errors.New("no such host"))
	if got := ParseGatewayIP("nbb.cnodelink.com"); got != "" {
		t.Fatalf("unresolvable: %q", got)
	}
	stubLookup(t, []net.IP{net.ParseIP("127.0.0.1")}, nil)
	if got := ParseGatewayIP("nbb.cnodelink.com"); got != "" {
		t.Fatalf("loopback-only resolution must be rejected: %q", got)
	}
}

// v0.25.3: Normalize makes pasted whitespace harmless everywhere.
func TestNormalizeTrims(t *testing.T) {
	p := ProfileConfig{
		Domain:          "  gw.example.com ",
		GatewayIP:       " 203.0.113.7 ",
		ExitNodeLink:    " ss://abc ",
		ClientCIDRs:     []string{" 203.0.113.0/24 ", "", "  "},
		CustomDirect:    []string{" example.cn "},
		ForeignUpstream: " 8.8.8.8:53 ",
	}
	p.Normalize()
	if p.Domain != "gw.example.com" || p.GatewayIP != "203.0.113.7" || p.ExitNodeLink != "ss://abc" || p.ForeignUpstream != "8.8.8.8:53" {
		t.Fatalf("scalars not trimmed: %+v", p)
	}
	if len(p.ClientCIDRs) != 1 || p.ClientCIDRs[0] != "203.0.113.0/24" {
		t.Fatalf("cidrs not trimmed/cleaned: %v", p.ClientCIDRs)
	}
	if len(p.CustomDirect) != 1 || p.CustomDirect[0] != "example.cn" {
		t.Fatalf("custom direct not trimmed: %v", p.CustomDirect)
	}
}

// v0.25.3: Validate speaks operator Chinese — which field, what's
// wrong, what it should look like. The panel shows these verbatim.
func TestValidateChineseMessages(t *testing.T) {
	base := func() ProfileConfig {
		p := DefaultProfile()
		p.Domain = "gw.example.com"
		p.CertFile = "/tmp/cert.pem"
		p.KeyFile = "/tmp/key.pem"
		return p
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("base profile must validate: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*ProfileConfig)
		want   string
	}{
		{"domain empty", func(p *ProfileConfig) { p.Domain = "" }, "网关域名没有填"},
		{"domain with scheme", func(p *ProfileConfig) { p.Domain = "https://gw.example.com" }, "网关域名"},
		{"domain is an IP-ish string in gateway_ip", func(p *ProfileConfig) { p.GatewayIP = "nbb.cnodelink.com" }, "网关公网 IP"},
		{"gateway_ip garbage", func(p *ProfileConfig) { p.GatewayIP = "abc" }, "不是 IPv4 地址"},
		{"bad cidr", func(p *ProfileConfig) { p.ClientCIDRs = []string{"203.0.113.0/33"} }, "来源白名单"},
		{"foreign upstream no port", func(p *ProfileConfig) { p.ForeignUpstream = "8.8.8.8" }, "国外上游 DNS"},
		{"cn doh not https", func(p *ProfileConfig) { p.CNUpstreamDoH = "http://dns.example.com/dns-query" }, "国内上游 DoH"},
		{"chain missing addr", func(p *ProfileConfig) { p.ExitKind = ExitChain }, "中转链"},
		{"chain bad addr", func(p *ProfileConfig) { p.ExitKind = ExitChain; p.ExitChainAddr = "127.0.0.1" }, "SOCKS5 地址"},
		{"singbox missing link", func(p *ProfileConfig) { p.ExitKind = ExitSingBox }, "节点链接"},
		{"cert missing", func(p *ProfileConfig) { p.CertFile = "" }, "证书"},
	}
	for _, c := range cases {
		p := base()
		c.mutate(&p)
		err := p.Validate()
		if err == nil {
			t.Errorf("%s: expected error", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %q does not contain %q", c.name, err.Error(), c.want)
		}
	}
}
