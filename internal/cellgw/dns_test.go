package cellgw

import (
	"context"
	"net"
	"testing"

	"github.com/miekg/dns"
)

// fakeResolver returns canned answers and records what it was asked.
type fakeResolver struct {
	answers map[string][]net.IP // name -> A ips
	lastECS net.IP
	calls   int
	err     error // when set, every exchange fails with it
}

func (f *fakeResolver) Exchange(ctx context.Context, q *dns.Msg, clientSubnet net.IP) (*dns.Msg, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	f.lastECS = clientSubnet
	m := new(dns.Msg)
	m.SetReply(q)
	name := normalizeDomain(q.Question[0].Name)
	if q.Question[0].Qtype == dns.TypeA {
		for _, ip := range f.answers[name] {
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
				A:   ip,
			})
		}
	}
	return m, nil
}

func testEngine() (*Engine, *fakeResolver, *fakeResolver) {
	cn := &fakeResolver{answers: map[string][]net.IP{
		"www.baidu.com": {net.ParseIP("110.242.68.3")},
		"unlisted.cn":   {net.ParseIP("101.226.4.6")},
	}}
	foreign := &fakeResolver{answers: map[string][]net.IP{
		// unlisted.cn resolves to a CN IP abroad too (geoip stage-2 hit)
		"unlisted.cn":   {net.ParseIP("101.226.4.6")},
		"example.com":   {net.ParseIP("93.184.216.34")},
		"proxy.example": {net.ParseIP("93.184.216.35")},
	}}
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.ClientCIDRs = []string{"100.64.0.0/10"}
	cfg.CertFile, cfg.KeyFile = "x", "y"
	cfg.CustomProxy = []string{"proxy.example"}
	sets := RuleSets{
		GeositeCN: NewDomainSet("baidu.com"),
		Ads:       NewDomainSet("doubleclick.net"),
		GeoIPCN:   NewCIDRSet("101.0.0.0/8"),
	}
	return NewEngine(cfg, sets, cn, foreign), cn, foreign
}

func queryA(name string) *dns.Msg {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), dns.TypeA)
	return m
}

var clientIP = net.ParseIP("100.64.7.9")

func TestDecideGeositeCNGoesDirectWithECS(t *testing.T) {
	e, cn, _ := testEngine()
	resp := e.Decide(context.Background(), queryA("www.baidu.com"), clientIP)
	ip := firstA(resp)
	if ip == nil || ip.String() != "110.242.68.3" {
		t.Fatalf("expected CN upstream answer 110.242.68.3, got %v (resp %+v)", ip, resp.Answer)
	}
	if cn.lastECS == nil || cn.lastECS.String() != "100.64.7.0" {
		t.Fatalf("expected ECS 100.64.7.0/24, got %v", cn.lastECS)
	}
}

func TestDecideAdsNXDOMAIN(t *testing.T) {
	e, _, _ := testEngine()
	resp := e.Decide(context.Background(), queryA("ads.doubleclick.net"), clientIP)
	if resp.Rcode != dns.RcodeNameError {
		t.Fatalf("expected NXDOMAIN, got rcode %d", resp.Rcode)
	}
}

func TestDecideCustomProxyGatewayAnswer(t *testing.T) {
	e, _, _ := testEngine()
	resp := e.Decide(context.Background(), queryA("proxy.example"), clientIP)
	ip := firstA(resp)
	if ip == nil || ip.String() != "203.0.113.7" {
		t.Fatalf("expected gateway IP answer, got %v", ip)
	}
	if resp.Answer[0].Header().Ttl != 60 {
		t.Fatalf("gateway answer TTL = %d, want 60", resp.Answer[0].Header().Ttl)
	}
	// association recorded for SNI-less takeover
	dom, unique := e.Assoc().Lookup(clientIP)
	if !unique || dom != "proxy.example" {
		t.Fatalf("assoc lookup = %q,%v want proxy.example,true", dom, unique)
	}
}

func TestDecideUnlistedCNIPGoesDirect(t *testing.T) {
	e, cn, _ := testEngine()
	resp := e.Decide(context.Background(), queryA("unlisted.cn"), clientIP)
	ip := firstA(resp)
	if ip == nil || ip.String() != "101.226.4.6" {
		t.Fatalf("expected direct CN answer, got %v", ip)
	}
	if cn.calls == 0 {
		t.Fatal("expected the CN resolver to be consulted for the geoip-hit domain")
	}
}

func TestDecideUnlistedForeignGoesGateway(t *testing.T) {
	e, _, _ := testEngine()
	resp := e.Decide(context.Background(), queryA("example.com"), clientIP)
	ip := firstA(resp)
	if ip == nil || ip.String() != "203.0.113.7" {
		t.Fatalf("expected gateway answer for foreign domain, got %v", ip)
	}
}

func TestDecideNODATA(t *testing.T) {
	e, _, _ := testEngine()
	for _, qt := range []uint16{dns.TypeAAAA, dns.TypeHTTPS, dns.TypeSVCB} {
		m := new(dns.Msg)
		m.SetQuestion("example.com.", qt)
		resp := e.Decide(context.Background(), m, clientIP)
		if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 0 {
			t.Fatalf("qtype %d: expected NODATA, got rcode=%d answers=%d", qt, resp.Rcode, len(resp.Answer))
		}
	}
}

func TestDecideWhitelistRefused(t *testing.T) {
	e, _, _ := testEngine()
	resp := e.Decide(context.Background(), queryA("www.baidu.com"), net.ParseIP("8.8.8.8"))
	if resp.Rcode != dns.RcodeRefused {
		t.Fatalf("expected REFUSED for non-whitelisted source, got %d", resp.Rcode)
	}
}

func TestDomainSetSuffixMatch(t *testing.T) {
	s := NewDomainSet("example.com", ".foo.cn")
	for _, yes := range []string{"example.com", "a.example.com", "a.b.example.com", "foo.cn", "x.foo.cn"} {
		if !s.Contains(yes) {
			t.Errorf("expected %q to match", yes)
		}
	}
	for _, no := range []string{"notexample.com", "example.com.evil.com", "bar.cn", "ample.com"} {
		if s.Contains(no) {
			t.Errorf("expected %q NOT to match", no)
		}
	}
}
