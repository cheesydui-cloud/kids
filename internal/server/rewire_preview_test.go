package server

// Topology drag-rewire (v0.26.5): the preview endpoint re-runs the submit
// path's checks read-only (binding expansion, owner grants, quota), and
// the admin topology payload carries the drag pre-judgement data
// (bindings, node roles, per-chain via_node_ids / draggable /
// owner_grants). The user-side payload must stay free of all of it.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"nft/internal/db"
)

func seedRewireScene(t *testing.T, s *Server, uid int64) {
	t.Helper()
	d := s.DB
	now := time.Now().Unix()
	nodes := []struct {
		id    int64
		name  string
		relay string
	}{
		{11, "入口·东京", "133.11.1.1"},
		{12, "中转·美国", "8.8.8.8"},
		{13, "中转·德国", "217.6.100.1"},
		{14, "中转·未绑定", "1.0.1.1"},
	}
	for _, n := range nodes {
		if _, err := d.Exec(`INSERT INTO nodes (id, name, address, secret, relay_host, roles, last_seen, created_at, port_range)
			VALUES (?,?, '', ?, ?, 3, ?, ?, '20000-40000')`, n.id, n.name, fmt.Sprintf("tok%d", n.id), n.relay, now+86400, now); err != nil {
			t.Fatal(err)
		}
	}
	// Binding edges: 11→12, 11→13 (14 deliberately unbound).
	for _, e := range [][2]int64{{11, 12}, {11, 13}} {
		if _, err := d.Exec(`INSERT INTO node_bindings (upstream_node_id, downstream_node_id, mode) VALUES (?,?, 'kernel')`, e[0], e[1]); err != nil {
			t.Fatal(err)
		}
	}
	// The owner is granted the entry and via 12 — but NOT via 13.
	for _, nid := range []int64{11, 12} {
		if err := db.GrantNode(d, uid, nid, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	// Rule 101: user-owned, entry 11 via [12], exit DE:443, port 31001.
	if _, err := d.Exec(`INSERT INTO rules (id, node_id, owner_id, name, proto, exit_host, exit_port, via_node_ids, entry_listen_port, created_at)
		VALUES (101, 11, ?, '用户链', 'tcp', '217.6.100.1', 443, '[12]', 31001, ?)`, uid, now); err != nil {
		t.Fatal(err)
	}
	// Rule 102: admin-owned, direct, exit TEST-NET:443.
	if _, err := d.Exec(`INSERT INTO rules (id, node_id, owner_id, name, proto, exit_host, exit_port, via_node_ids, entry_listen_port, created_at)
		VALUES (102, 11, NULL, '管理员直连', 'tcp', '203.0.113.9', 443, '[]', 31002, ?)`, now); err != nil {
		t.Fatal(err)
	}
	hops := []struct{ rule, pos, node int64 }{
		{101, 0, 11}, {101, 1, 12}, {102, 0, 11},
	}
	for _, h := range hops {
		if _, err := d.Exec(`INSERT INTO rule_hops (rule_id, position, node_id, proto, listen_port, target_host, target_port, mode, via_node_id)
			VALUES (?,?,?, 'tcp', ?, '203.0.113.9', 443, 'kernel', ?)`, h.rule, h.pos, h.node, 30000+h.rule, h.node); err != nil {
			t.Fatal(err)
		}
	}
}

type rewireCheckT struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

type rewirePreviewT struct {
	OK            bool           `json:"ok"`
	Checks        []rewireCheckT `json:"checks"`
	EntryEndpoint string         `json:"entry_endpoint"`
	Exit          string         `json:"exit"`
}

func (p *rewirePreviewT) check(key string) *rewireCheckT {
	for i := range p.Checks {
		if p.Checks[i].Key == key {
			return &p.Checks[i]
		}
	}
	return nil
}

func doPreview(t *testing.T, s *Server, cookie *http.Cookie, ruleID int64, body string) *rewirePreviewT {
	t.Helper()
	rec := topoGateDo(t, s, "POST", fmt.Sprintf("/api/rules/%d/rewire/preview", ruleID), cookie, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview %d: %d %s", ruleID, rec.Code, rec.Body.String())
	}
	var p rewirePreviewT
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestRewirePreviewChecks(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	uid, _ := loginAsUser(t, d, 10)
	seedRewireScene(t, s, uid)

	// Ungranted via 13: path is legal (binding exists) but the grant
	// check must fail and the whole preview must report not-ok.
	p := doPreview(t, s, admin, 101, `{"via_node_ids":[13],"exit":"217.6.100.1:443"}`)
	if p.OK {
		t.Errorf("preview via 13 (ungranted) ok=true, want false; checks=%+v", p.Checks)
	}
	if c := p.check("grant"); c == nil || c.OK {
		t.Errorf("grant check = %+v, want present and failing", c)
	}
	if c := p.check("path"); c == nil || !c.OK {
		t.Errorf("path check = %+v, want ok (binding 11→13 exists)", c)
	}

	// Unbound via 14: the binding-graph expansion itself must refuse.
	p = doPreview(t, s, admin, 101, `{"via_node_ids":[14],"exit":"217.6.100.1:443"}`)
	if c := p.check("path"); c == nil || c.OK {
		t.Errorf("path check for unbound via = %+v, want failing", c)
	}
	if p.OK {
		t.Errorf("preview via 14 (unbound) ok=true, want false")
	}

	// Duplicate logical node: path check fails.
	p = doPreview(t, s, admin, 101, `{"via_node_ids":[12,12],"exit":"217.6.100.1:443"}`)
	if c := p.check("path"); c == nil || c.OK {
		t.Errorf("path check for duplicate via = %+v, want failing", c)
	}

	// Unchanged path: everything passes, entry endpoint is reported.
	p = doPreview(t, s, admin, 101, `{"via_node_ids":[12],"exit":"217.6.100.1:443"}`)
	if !p.OK {
		t.Fatalf("preview unchanged path ok=false; checks=%+v", p.Checks)
	}
	if p.EntryEndpoint == "" || p.Exit != "217.6.100.1:443" {
		t.Errorf("entry_endpoint=%q exit=%q, want endpoint set and exit echoed", p.EntryEndpoint, p.Exit)
	}

	// Admin-owned rule: no grant restriction, preview passes with a
	// granted via the user lacks.
	p = doPreview(t, s, admin, 102, `{"via_node_ids":[13],"exit":"203.0.113.9:443"}`)
	if !p.OK {
		t.Errorf("preview admin-owned via 13 ok=false; checks=%+v", p.Checks)
	}
	if c := p.check("grant"); c == nil || !c.OK {
		t.Errorf("grant check for admin-owned = %+v, want ok", c)
	}
}

type topoDragChainT struct {
	RuleID          int64   `json:"rule_id"`
	ViaNodeIDs      []int64 `json:"via_node_ids"`
	Draggable       bool    `json:"draggable"`
	EntryListenPort int     `json:"entry_listen_port"`
	OwnerGrants     []int64 `json:"owner_grants"`
}

type topoDragPayload struct {
	Bindings []struct {
		From int64 `json:"from"`
		To   int64 `json:"to"`
	} `json:"bindings"`
	Nodes []struct {
		ID    int64 `json:"id"`
		Roles int64 `json:"roles"`
	} `json:"nodes"`
	Chains []topoDragChainT `json:"chains"`
}

func TestTopologyDragPayloadAdminVsUser(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	uid, user := loginAsUser(t, d, 10)
	seedRewireScene(t, s, uid)

	rec := topoGateDo(t, s, "GET", "/api/topology", admin, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin topology: %d %s", rec.Code, rec.Body.String())
	}
	var p topoDragPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Bindings) != 2 {
		t.Errorf("admin bindings = %v, want 2 edges", p.Bindings)
	}
	roles := map[int64]int64{}
	for _, n := range p.Nodes {
		roles[n.ID] = n.Roles
	}
	if roles[11] != 3 || roles[12] != 3 {
		t.Errorf("node roles = %v, want 3/3", roles)
	}
	var c101 *topoDragChainT
	for i := range p.Chains {
		if p.Chains[i].RuleID == 101 {
			c101 = &p.Chains[i]
		}
	}
	if c101 == nil {
		t.Fatal("chain 101 missing")
	}
	if len(c101.ViaNodeIDs) != 1 || c101.ViaNodeIDs[0] != 12 {
		t.Errorf("chain 101 via_node_ids = %v, want [12]", c101.ViaNodeIDs)
	}
	if !c101.Draggable {
		t.Errorf("chain 101 draggable=false, want true (physical == logical)")
	}
	if c101.EntryListenPort != 31001 {
		t.Errorf("chain 101 entry_listen_port = %d, want 31001", c101.EntryListenPort)
	}
	grants := map[int64]bool{}
	for _, g := range c101.OwnerGrants {
		grants[g] = true
	}
	if !grants[11] || !grants[12] || grants[13] {
		t.Errorf("chain 101 owner_grants = %v, want {11,12} only", c101.OwnerGrants)
	}

	// User side: no bindings, no roles, no owner_grants.
	rec = topoGateDo(t, s, "GET", "/api/my/topology", user, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("user topology: %d %s", rec.Code, rec.Body.String())
	}
	var up topoDragPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatal(err)
	}
	if len(up.Bindings) != 0 {
		t.Errorf("user bindings = %v, want none", up.Bindings)
	}
	for _, n := range up.Nodes {
		if n.Roles != 0 {
			t.Errorf("user node %d roles = %d, want 0 (absent)", n.ID, n.Roles)
		}
	}
	for _, c := range up.Chains {
		if c.OwnerGrants != nil {
			t.Errorf("user chain %d owner_grants = %v, want null", c.RuleID, c.OwnerGrants)
		}
	}
}
