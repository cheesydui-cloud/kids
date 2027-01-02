package server

// Topology payload additions for the flag / merged-exit / rate-window
// release: per-hop GeoIP country, per-chain exit country, exit host/port
// split (the frontend merges exits by host), and the trailing-5-minute
// byte window. Countries below are verified against the embedded DB-IP
// lite table: 133.11.1.1=JP, 8.8.8.8=US, 217.6.100.1=DE, 203.0.113.9=""
// (TEST-NET, no country — must stay empty, never guessed).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

type topoNodeT struct {
	ID      int64  `json:"id"`
	Country string `json:"country"`
}

type topoHopT struct {
	NodeID  int64  `json:"node_id"`
	Country string `json:"country"`
}

type topoChainT struct {
	RuleID      int64      `json:"rule_id"`
	Exit        string     `json:"exit"`
	ExitHost    string     `json:"exit_host"`
	ExitPort    int        `json:"exit_port"`
	ExitCountry string     `json:"exit_country"`
	RecentBytes int64      `json:"recent_bytes"`
	Hops        []topoHopT `json:"hops"`
}

type topoPayload struct {
	Nodes  []topoNodeT  `json:"nodes"`
	Chains []topoChainT `json:"chains"`
}

func seedTopoGeoScene(t *testing.T, s *Server, ownerID *int64) {
	t.Helper()
	d := s.DB
	now := time.Now().Unix()
	for _, n := range []struct {
		id    int64
		name  string
		relay string
	}{
		{11, "入口·东京", "133.11.1.1"},
		{12, "中转·美国", "8.8.8.8"},
	} {
		if _, err := d.Exec(`INSERT INTO nodes (id, name, address, secret, relay_host, last_seen, created_at, port_range)
			VALUES (?,?, '', ?, ?, ?, ?, '20000-40000')`, n.id, n.name, fmt.Sprintf("tok%d", n.id), n.relay, now+86400, now); err != nil {
			t.Fatal(err)
		}
	}
	rules := []struct {
		id    int64
		entry int64
		name  string
		host  string
		port  int
		via   string
	}{
		{101, 11, "东京→美国→德国", "217.6.100.1", 443, "[12]"},
		{102, 11, "东京直连·德国二口", "217.6.100.1", 8443, "[]"},
		{103, 11, "东京直连·无归属", "203.0.113.9", 443, "[]"},
	}
	for _, r := range rules {
		var owner any
		if ownerID != nil {
			owner = *ownerID
		}
		if _, err := d.Exec(`INSERT INTO rules (id, node_id, owner_id, name, proto, exit_host, exit_port, via_node_ids, created_at)
			VALUES (?,?,?,?, 'tcp', ?, ?, ?, ?)`, r.id, r.entry, owner, r.name, r.host, r.port, r.via, now); err != nil {
			t.Fatal(err)
		}
	}
	hops := []struct {
		rule, pos, node int64
		target          string
		tport           int
	}{
		{101, 0, 11, "8.8.8.8", 20001},
		{101, 1, 12, "217.6.100.1", 443},
		{102, 0, 11, "217.6.100.1", 8443},
		{103, 0, 11, "203.0.113.9", 443},
	}
	for _, h := range hops {
		if _, err := d.Exec(`INSERT INTO rule_hops (rule_id, position, node_id, proto, listen_port, target_host, target_port, mode, via_node_id)
			VALUES (?,?,?, 'tcp', ?, ?, ?, 'kernel', ?)`, h.rule, h.pos, h.node, 30000+h.rule*10+h.pos, h.target, h.tport, h.node); err != nil {
			t.Fatal(err)
		}
	}
}

func chainByRule(p *topoPayload, id int64) *topoChainT {
	for i := range p.Chains {
		if p.Chains[i].RuleID == id {
			return &p.Chains[i]
		}
	}
	return nil
}

func TestTopologyGeoAndRecentBytes(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	uid, user := loginAsUser(t, d, 10)
	seedTopoGeoScene(t, s, &uid)

	// Feed the 5-minute window directly: rule 101 moved 123456 bytes.
	s.Hub.rateWin.add(101, 123456, time.Now())

	rec := topoGateDo(t, s, "GET", "/api/topology", admin, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin topology: %d %s", rec.Code, rec.Body.String())
	}
	var p topoPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	c101 := chainByRule(&p, 101)
	if c101 == nil {
		t.Fatal("chain 101 missing")
	}
	if c101.ExitCountry != "DE" || c101.ExitHost != "217.6.100.1" || c101.ExitPort != 443 {
		t.Errorf("chain 101 exit = %q %q:%d, want DE 217.6.100.1:443", c101.ExitCountry, c101.ExitHost, c101.ExitPort)
	}
	if len(c101.Hops) != 2 || c101.Hops[0].Country != "JP" || c101.Hops[1].Country != "US" {
		t.Errorf("chain 101 hop countries = %+v, want [JP US]", c101.Hops)
	}
	if c101.RecentBytes != 123456 {
		t.Errorf("chain 101 recent_bytes = %d, want 123456", c101.RecentBytes)
	}
	c102 := chainByRule(&p, 102)
	if c102 == nil || c102.ExitHost != "217.6.100.1" || c102.ExitPort != 8443 {
		t.Errorf("chain 102 (same host, second port) = %+v, want host 217.6.100.1 port 8443", c102)
	}
	c103 := chainByRule(&p, 103)
	if c103 == nil || c103.ExitCountry != "" {
		t.Errorf("chain 103 exit_country = %+v, want empty for TEST-NET exit", c103)
	}
	nodeCC := map[int64]string{}
	for _, n := range p.Nodes {
		nodeCC[n.ID] = n.Country
	}
	if nodeCC[11] != "JP" || nodeCC[12] != "US" {
		t.Errorf("node countries = %v, want 11=JP 12=US", nodeCC)
	}

	// User side sees the same country data for their own chains.
	rec = topoGateDo(t, s, "GET", "/api/my/topology", user, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("user topology: %d %s", rec.Code, rec.Body.String())
	}
	var up topoPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatal(err)
	}
	uc := chainByRule(&up, 101)
	if uc == nil || uc.ExitCountry != "DE" || len(uc.Hops) == 0 || uc.Hops[0].Country != "JP" {
		t.Errorf("user chain 101 = %+v, want exit DE + JP entry hop", uc)
	}
}
