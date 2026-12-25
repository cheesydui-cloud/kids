package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// Tests for the v0.25.3 batch: the gateway_ip root-cause fix (a
// domain-shaped RelayHost must never be copied into GatewayIP),
// unified auto-IP resolution (incl. CF sync), input trimming, and
// operator-Chinese validation errors.

func stubCellgwDNS(t *testing.T, ips []net.IP, err error) {
	t.Helper()
	orig := cellgw.LookupIPFunc
	cellgw.LookupIPFunc = func(string) ([]net.IP, error) { return ips, err }
	t.Cleanup(func() { cellgw.LookupIPFunc = orig })
}

// --- The reported bug, reproduced -------------------------------------
//
// The admin filled ONLY the gateway domain (nbb.cnodelink.com — which
// is also this node's relay domain) and left 网关公网 IP blank. The
// old save path copied node.RelayHost verbatim into the validation
// copy's GatewayIP and then rejected its own value with
// `gateway_ip "nbb.cnodelink.com" is not an IPv4 address`.

func TestCellgwSaveDomainRelayHostStaysAuto(t *testing.T) {
	stubCellgwDNS(t, []net.IP{net.ParseIP("203.0.113.7")}, nil)
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "gw-domain-relay", "nbb.cnodelink.com")

	prof := repoBaseProfile()
	prof.Domain = "nbb.cnodelink.com"
	prof.GatewayIP = "" // 留空自动 — the exact user input
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("save with domain relay host must succeed, got %d: %s", rec.Code, rec.Body.String())
	}
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil || raw == "" {
		t.Fatalf("stored config: raw=%q err=%v", raw, err)
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles[0]
	if p.GatewayIP != "" {
		t.Fatalf("stored gateway_ip must stay empty (auto), got %q — the domain must never be written into it", p.GatewayIP)
	}
	if p.Domain != "nbb.cnodelink.com" {
		t.Fatalf("stored domain = %q", p.Domain)
	}
}

func TestCellgwSaveDomainRelayHostUnresolvableStillSaves(t *testing.T) {
	// Even when the relay domain cannot be resolved from the panel
	// host, "auto" stays a legal value: the agent resolves its own
	// address at launch. The save must not invent an error (and must
	// never stuff the domain into gateway_ip to create one).
	stubCellgwDNS(t, nil, errors.New("no such host"))
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "gw-domain-nodns", "nbb.cnodelink.com")

	prof := repoBaseProfile()
	prof.Domain = "nbb.cnodelink.com"
	prof.GatewayIP = ""
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("save must succeed even when the relay domain does not resolve here: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCellgwSaveHandFilledDomainAsIPRejectedInChinese(t *testing.T) {
	// Control case: a HAND-FILLED gateway_ip that is a domain is a
	// real operator error and must still be refused — in Chinese.
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "gw-badip", "203.0.113.7")

	prof := repoBaseProfile()
	prof.GatewayIP = "nbb.cnodelink.com"
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("hand-filled domain as IP must be refused: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "网关公网 IP") || !strings.Contains(rec.Body.String(), "不是 IPv4 地址") {
		t.Fatalf("error must be operator Chinese naming the field, got %s", rec.Body.String())
	}
}

// --- Trimming -----------------------------------------------------------

func TestCellgwSaveTrimsWhitespace(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "gw-trim", "203.0.113.7")

	prof := repoBaseProfile()
	prof.Domain = "  gw.example.com " // the user's first v0.25.2 error
	prof.GatewayIP = " 203.0.113.7 "
	prof.ForeignUpstream = " 8.8.8.8:53 "
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("pasted whitespace must not fail the save: %d %s", rec.Code, rec.Body.String())
	}
	_, raw, _ := db.GetCellgwConfig(d, n.ID)
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles[0]
	if p.Domain != "gw.example.com" || p.GatewayIP != "203.0.113.7" || p.ForeignUpstream != "8.8.8.8:53" {
		t.Fatalf("stored values not trimmed: %+v", p)
	}
}

// --- Hand-pasted link precheck -------------------------------------------

func TestCellgwSaveBadHandLinkChinese(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "gw-badlink", "203.0.113.7")

	prof := repoBaseProfile()
	prof.ExitKind = cellgw.ExitSingBox
	prof.ExitNodeLink = "vless://not-a-uuid@203.0.113.20:443"
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad hand link must be refused at save: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "节点链接解析失败") || !strings.Contains(body, "UUID") {
		t.Fatalf("error must be Chinese and name the problem, got %s", body)
	}
	if strings.Contains(body, "is not a UUID") {
		t.Fatalf("raw English parser error leaked to the panel: %s", body)
	}

	prof.ExitNodeLink = testSSLink
	rec = saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid ss link must save: %d %s", rec.Code, rec.Body.String())
	}
}

// --- CF sync with a domain-shaped relay host ------------------------------

func TestCellgwCFSyncResolvesRelayDomain(t *testing.T) {
	stubCellgwDNS(t, []net.IP{net.ParseIP("203.0.113.7")}, nil)
	m := &cfMock{
		zones:   `[{"id":"zone1","name":"cnodelink.com"}]`,
		records: `[]`,
	}
	s, admin, d := cfTestServer(t, m)
	n := mkCellgwNode(t, d, "cf-domain-relay", "nbb.cnodelink.com")

	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/cf-sync", n.ID),
		map[string]any{"zone_id": "zone1", "zone_name": "cnodelink.com", "prefix": "nbb"})
	if rec.Code != http.StatusOK {
		t.Fatalf("sync with domain relay host must succeed via DNS resolution: %d %s", rec.Code, rec.Body.String())
	}
	if len(m.posts) != 1 || m.posts[0]["content"] != "203.0.113.7" || m.posts[0]["name"] != "nbb.cnodelink.com" {
		t.Fatalf("CF posts = %+v (want A nbb.cnodelink.com → resolved 203.0.113.7)", m.posts)
	}
	var resp struct {
		IP         string `json:"ip"`
		IPSource   string `json:"ip_source"`
		IPHost     string `json:"ip_host"`
		IPSourceCN string `json:"ip_source_cn"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.IP != "203.0.113.7" || resp.IPSource != "resolved" || resp.IPHost != "nbb.cnodelink.com" || !strings.Contains(resp.IPSourceCN, "nbb.cnodelink.com") {
		t.Fatalf("resp source = %+v", resp)
	}
	_, raw, _ := db.GetCellgwConfig(d, n.ID)
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles[0]
	if p.CFRecordIP != "203.0.113.7" || p.CFRecordIPSource != "resolved" || p.CFRecordIPHost != "nbb.cnodelink.com" {
		t.Fatalf("stored sync state = %+v", p)
	}
	if p.GatewayIP != "" {
		t.Fatalf("sync must not write gateway_ip, got %q", p.GatewayIP)
	}
}

func TestCellgwCFSyncUnresolvableRelayDomain(t *testing.T) {
	stubCellgwDNS(t, nil, errors.New("no such host"))
	m := &cfMock{
		zones:   `[{"id":"zone1","name":"cnodelink.com"}]`,
		records: `[]`,
	}
	s, admin, d := cfTestServer(t, m)
	n := mkCellgwNode(t, d, "cf-domain-nodns", "nbb.cnodelink.com")

	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/cf-sync", n.ID),
		map[string]any{"zone_id": "zone1", "zone_name": "cnodelink.com", "prefix": "nbb"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unresolvable relay domain must refuse sync: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "解析不出 IPv4") {
		t.Fatalf("error must explain the resolution failure in Chinese, got %s", rec.Body.String())
	}
	if len(m.posts) != 0 || len(m.puts) != 0 {
		t.Fatal("no CF write may happen when no IPv4 can be determined")
	}
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if raw != "" {
		t.Fatalf("failed sync must not write any config field, got %s", raw)
	}
}

// --- resolveCellgwGatewayIP unit table -------------------------------------

func TestResolveCellgwGatewayIP(t *testing.T) {
	stubCellgwDNS(t, []net.IP{net.ParseIP("203.0.113.99")}, nil)
	mkNode := func(relay, backend string) *db.Node {
		return &db.Node{RelayHost: relay, BackendIP: backend}
	}
	cases := []struct {
		name       string
		node       *db.Node
		manual     string
		wantIP     string
		wantSource string
		wantHost   string
	}{
		{"manual wins", mkNode("203.0.113.7", ""), "198.51.100.5", "198.51.100.5", "manual", ""},
		{"manual garbage yields nothing", mkNode("203.0.113.7", ""), "nbb.cnodelink.com", "", "", ""},
		{"relay literal", mkNode("203.0.113.7", ""), "", "203.0.113.7", "node", ""},
		{"backend ip for domain relay", mkNode("nbb.cnodelink.com", "203.0.113.8"), "", "203.0.113.8", "node", ""},
		{"domain resolved", mkNode("nbb.cnodelink.com", ""), "", "203.0.113.99", "resolved", "nbb.cnodelink.com"},
		{"nothing available", mkNode("", ""), "", "", "", ""},
	}
	for _, c := range cases {
		ip, source, host := resolveCellgwGatewayIP(c.node, c.manual)
		if ip != c.wantIP || source != c.wantSource || host != c.wantHost {
			t.Errorf("%s: got (%q,%q,%q), want (%q,%q,%q)", c.name, ip, source, host, c.wantIP, c.wantSource, c.wantHost)
		}
	}
}
