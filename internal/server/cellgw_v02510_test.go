package server

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// v0.25.10: the enable gate hard-blocks a PROVEN gateway-domain
// mismatch (the v0.25.9-era production shape: node IP known, CF A
// record stale → the phone DoTs to another machine), and only that:
// an unresolvable domain must NOT block (server-side DNS hiccups
// must not brick enables; the precheck's soft item covers it).

func TestV02510EnableBlockedOnProvenDomainMismatch(t *testing.T) {
	old := cellgwLookupIP
	cellgwLookupIP = func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("198.51.100.9")}, nil // some other machine
	}
	defer func() { cellgwLookupIP = old }()

	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n, err := db.CreateNode(d, "mismatch-node", "", "tok-mismatch")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE nodes SET agent_version = 'v0.25.0' WHERE id = ?`, n.ID); err != nil {
		t.Fatal(err)
	}
	rec := postCellgw(t, s, admin, n.ID, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("enable with domain elsewhere: code = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "不是本节点") {
		t.Fatalf("error must name the mismatch: %s", rec.Body.String())
	}
	if enabled, _, err := db.GetCellgwConfig(d, n.ID); err != nil || enabled {
		t.Fatalf("blocked enable stored state: enabled=%v err=%v", enabled, err)
	}
}

func TestV02510EnableAllowedWhenDomainUnresolvable(t *testing.T) {
	old := cellgwLookupIP
	cellgwLookupIP = func(string) ([]net.IP, error) {
		return nil, errors.New("no such host")
	}
	defer func() { cellgwLookupIP = old }()

	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n, err := db.CreateNode(d, "unresolvable-node", "", "tok-unresolvable")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE nodes SET agent_version = 'v0.25.0' WHERE id = ?`, n.ID); err != nil {
		t.Fatal(err)
	}
	if rec := postCellgw(t, s, admin, n.ID, true); rec.Code != http.StatusOK {
		t.Fatalf("enable with unresolvable domain: code = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
}

// v0.25.10: fillCellgwGatewayIPs must not push a legacy domain-form
// GatewayIP (the pre-v0.25.3 save path's own residue) to the agent:
// it breaks nft rendering and nils the DNS engine's gateway IP. A
// bare re-push (no re-save, so no validation) has to heal it.
func TestV02510FillDiscardsDomainFormGatewayIP(t *testing.T) {
	node := &db.Node{BackendIP: "203.0.113.7"}
	cfg := cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{{
		Name:      "default",
		GatewayIP: "gw.example.com", // legacy residue: a hostname, not an IP
	}}}
	fillCellgwGatewayIPs(node, &cfg)
	if got := cfg.Profiles[0].GatewayIP; got != "203.0.113.7" {
		t.Fatalf("domain-form GatewayIP survived the fill: %q, want the resolved node IP", got)
	}
	if cfg.Profiles[0].GatewayIPSource != cellgwIPSourceNode {
		t.Fatalf("source = %q, want %q", cfg.Profiles[0].GatewayIPSource, cellgwIPSourceNode)
	}

	// A valid hand-filled IPv4 is kept verbatim and stays manual.
	cfg2 := cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{{
		Name:      "default",
		GatewayIP: "198.51.100.23",
	}}}
	fillCellgwGatewayIPs(node, &cfg2)
	if got := cfg2.Profiles[0].GatewayIP; got != "198.51.100.23" {
		t.Fatalf("manual GatewayIP overwritten: %q", got)
	}
	if cfg2.Profiles[0].GatewayIPSource != cellgwIPSourceManual {
		t.Fatalf("manual source = %q, want %q", cfg2.Profiles[0].GatewayIPSource, cellgwIPSourceManual)
	}
}
