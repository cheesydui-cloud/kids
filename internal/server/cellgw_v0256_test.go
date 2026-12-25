package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// v0.25.6: the server never filled GatewayIP into the documents it
// pushed to the agent (formal config + precheck probe). The agent's
// own fill only knows its --relay-host flag, so a node shaped like
// the production one — RelayHost is a DOMAIN, the usable IPv4 lives
// only in the server-side BackendIP — ran with GatewayIP empty, and
// the agent folded that gap into its ports precheck as a blocking
// "conflict". These tests pin the fixed behaviour on exactly that
// node shape.

func setBackendIP(t *testing.T, d *sql.DB, nodeID int64, ip string) {
	t.Helper()
	if _, err := d.Exec(`UPDATE nodes SET backend_ip = ? WHERE id = ?`, ip, nodeID); err != nil {
		t.Fatal(err)
	}
}

// domainRelayNode builds the production shape: RelayHost is a
// domain, BackendIP carries the node's public IPv4, the profile
// leaves GatewayIP empty (auto).
func domainRelayNode(t *testing.T, d *sql.DB, name string) *db.Node {
	t.Helper()
	n := mkCellgwNode(t, d, name, "nnb.example.com")
	setBackendIP(t, d, n.ID, "82.40.32.51")
	n.BackendIP = "82.40.32.51"
	return n
}

func TestFillCellgwGatewayIPsFromBackendIP(t *testing.T) {
	node := &db.Node{RelayHost: "nnb.example.com", BackendIP: "82.40.32.51"}
	cfg := cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{{Name: "default"}}}
	fillCellgwGatewayIPs(node, &cfg)
	p := cfg.Profiles[0]
	if p.GatewayIP != "82.40.32.51" {
		t.Fatalf("GatewayIP = %q, want the BackendIP value", p.GatewayIP)
	}
	if p.GatewayIPSource != cellgwIPSourceNode {
		t.Fatalf("GatewayIPSource = %q, want %q", p.GatewayIPSource, cellgwIPSourceNode)
	}
}

func TestFillCellgwGatewayIPsKeepsManual(t *testing.T) {
	node := &db.Node{RelayHost: "nnb.example.com", BackendIP: "82.40.32.51"}
	cfg := cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{{
		Name: "default", GatewayIP: "203.0.113.99",
	}}}
	fillCellgwGatewayIPs(node, &cfg)
	p := cfg.Profiles[0]
	if p.GatewayIP != "203.0.113.99" || p.GatewayIPSource != cellgwIPSourceManual {
		t.Fatalf("manual value rewritten: %+v", p)
	}
}

func TestFillCellgwGatewayIPsNoSourceStaysEmpty(t *testing.T) {
	node := &db.Node{} // no relay host, no backend IP: nothing to fill
	cfg := cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{{Name: "default"}}}
	fillCellgwGatewayIPs(node, &cfg)
	if cfg.Profiles[0].GatewayIP != "" {
		t.Fatalf("GatewayIP = %q, want empty (agent fallback still applies)", cfg.Profiles[0].GatewayIP)
	}
}

// The formal config push must carry the filled IP + source, while
// the STORED document keeps GatewayIP empty (auto).
func TestBuildCellgwPushFillsGatewayIP(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := domainRelayNode(t, d, "push-fill")

	prof := repoBaseProfile()
	prof.Domain = "nnb.example.com"
	prof.GatewayIP = "" // auto
	prof.CertFile, prof.KeyFile = "", ""
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	push := s.Hub.buildCellgwPush(n.ID, false, raw)
	var pushed cellgw.NodeConfig
	if err := json.Unmarshal(push.Config, &pushed); err != nil {
		t.Fatal(err)
	}
	got := pushed.Profiles[0]
	if got.GatewayIP != "82.40.32.51" {
		t.Fatalf("pushed GatewayIP = %q, want 82.40.32.51 (BackendIP)", got.GatewayIP)
	}
	if got.GatewayIPSource != cellgwIPSourceNode {
		t.Fatalf("pushed GatewayIPSource = %q, want %q", got.GatewayIPSource, cellgwIPSourceNode)
	}
	// The stored document must NOT have been rewritten.
	var stored cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Profiles[0].GatewayIP != "" {
		t.Fatalf("stored GatewayIP = %q, want empty (auto preserved)", stored.Profiles[0].GatewayIP)
	}
}

func precheckItems(t *testing.T, s *Server, admin *http.Cookie, nodeID int64, prof cellgw.ProfileConfig) map[string]precheckItem {
	t.Helper()
	raw, _ := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/precheck", nodeID),
		map[string]any{"config": json.RawMessage(raw)})
	if rec.Code != http.StatusOK {
		t.Fatalf("precheck = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []precheckItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	m := map[string]precheckItem{}
	for _, it := range resp.Items {
		m[it.Key] = it
	}
	return m
}

// The precheck's gateway_ip item resolves through BackendIP on the
// production node shape, and the ports item no longer carries the
// gateway complaint.
func TestCellgwPrecheckGatewayIPFromBackendIP(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := domainRelayNode(t, d, "precheck-gwip")
	setAgentVersion(t, d, n.ID, "v0.25.5")

	old := cellgwLookupIP
	cellgwLookupIP = func(host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("82.40.32.51")}, nil
	}
	defer func() { cellgwLookupIP = old }()

	prof := repoBaseProfile()
	prof.Domain = "nnb.example.com"
	prof.GatewayIP = "" // auto
	items := precheckItems(t, s, admin, n.ID, prof)

	gw := items["gateway_ip"]
	if gw.OK == nil || !*gw.OK {
		t.Fatalf("gateway_ip = %+v, want ok via BackendIP", gw)
	}
	if !strings.Contains(gw.Detail, "82.40.32.51") || !strings.Contains(gw.Detail, "节点上报") {
		t.Fatalf("gateway_ip detail = %q, want the IP and its source", gw.Detail)
	}
	if it := items["domain_a"]; it.OK == nil || !*it.OK {
		t.Fatalf("domain_a = %+v, want ok", it)
	}
	if it := items["ports"]; strings.Contains(it.Detail, "网关公网 IP") {
		t.Fatalf("ports item still carries the gateway complaint: %q", it.Detail)
	}
}

// With every source empty, the gateway_ip item fails on its own
// with the consequence spelled out — and still nothing leaks into
// the ports item.
func TestCellgwPrecheckGatewayIPMissingEverywhere(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "precheck-gwip-none", "")
	setAgentVersion(t, d, n.ID, "v0.25.5")

	old := cellgwLookupIP
	cellgwLookupIP = func(host string) ([]net.IP, error) {
		return nil, fmt.Errorf("no such host")
	}
	defer func() { cellgwLookupIP = old }()

	prof := repoBaseProfile()
	prof.Domain = "gw.example.com"
	prof.GatewayIP = "" // auto, and nothing can resolve it
	items := precheckItems(t, s, admin, n.ID, prof)

	gw := items["gateway_ip"]
	if gw.OK == nil || *gw.OK {
		t.Fatalf("gateway_ip = %+v, want fail when no source yields an IP", gw)
	}
	if !strings.Contains(gw.Detail, "定不下来") || !strings.Contains(gw.Detail, "没法回答给手机") {
		t.Fatalf("gateway_ip detail = %q, want the gap and its consequence", gw.Detail)
	}
	if it := items["ports"]; strings.Contains(it.Detail, "网关公网 IP") {
		t.Fatalf("ports item carries the gateway complaint: %q", it.Detail)
	}
}
