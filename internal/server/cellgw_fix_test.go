package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// stubCellgwLookupAtNode points the DNS seam at the node's own IP:
// since v0.25.10 the enable gate hard-blocks a PROVEN domain→other-IP
// mismatch, so tests whose premise is "everything in order" must say
// the domain resolves to this node (real DNS for the fixture domain
// is environment-dependent and must not decide the outcome).
func stubCellgwLookupAtNode(t *testing.T, ip string) {
	t.Helper()
	old := cellgwLookupIP
	cellgwLookupIP = func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP(ip)}, nil
	}
	t.Cleanup(func() { cellgwLookupIP = old })
}

// Regression tests for the v0.25.0 audit items M4 (restore API) and
// L5/③ (agent version gate), fixed in v0.25.1.

func TestAgentSupportsCellgwVersions(t *testing.T) {
	cases := map[string]bool{
		"":        false, // never reported: unknown is not "new enough"
		"dev":     false,
		"v0.24.0": false,
		"0.24.9":  false,
		"v0.25.0": true,
		"0.25.0":  true,
		"v0.25.1": true,
		"v0.26.0": true,
		"v1.0.0":  true,
	}
	for v, want := range cases {
		if got := agentSupportsCellgw(v); got != want {
			t.Errorf("agentSupportsCellgw(%q) = %v, want %v", v, got, want)
		}
	}
}

func cellgwTestConfigJSON(t *testing.T) json.RawMessage {
	t.Helper()
	prof := cellgw.DefaultProfile()
	prof.Enabled = true
	prof.Domain = "gw.example.com"
	prof.GatewayIP = "203.0.113.7"
	prof.ClientCIDRs = []string{"203.0.113.0/24"}
	prof.CertFile = "/tmp/cert.pem"
	prof.KeyFile = "/tmp/key.pem"
	raw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func postCellgw(t *testing.T, s *Server, admin *http.Cookie, nodeID int64, enabled bool) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"enabled": enabled, "config": cellgwTestConfigJSON(t)})
	if err != nil {
		t.Fatal(err)
	}
	req := newTestRequest("POST", fmt.Sprintf("/api/nodes/%d/cellgw", nodeID), bytes.NewReader(body))
	req.AddCookie(admin)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

// L5/③: enabling the gateway on an old agent must be refused loudly
// (it used to be a silent no-op: old agents ignore the frame and no
// status ever comes back). Saving a DISABLED config stays allowed.
func TestCellgwSaveVersionGate(t *testing.T) {
	stubCellgwLookupAtNode(t, "203.0.113.7")
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n, err := db.CreateNode(d, "gate-node", "", "tok-gate")
	if err != nil {
		t.Fatal(err)
	}
	setVersion := func(v string) {
		if _, err := d.Exec(`UPDATE nodes SET agent_version = ? WHERE id = ?`, v, n.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Old agent: enable refused with the version named.
	setVersion("v0.24.0")
	rec := postCellgw(t, s, admin, n.ID, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("old agent enable: code = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Agent") || !strings.Contains(rec.Body.String(), "v0.25.0") {
		t.Fatalf("gate error must name the agent and the required version: %s", rec.Body.String())
	}
	// Nothing was stored by the refused save.
	if enabled, _, err := db.GetCellgwConfig(d, n.ID); err != nil || enabled {
		t.Fatalf("refused save stored state: enabled=%v err=%v", enabled, err)
	}
	// No version reported at all: also refused.
	setVersion("")
	if rec := postCellgw(t, s, admin, n.ID, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown-version enable: code = %d, want 400", rec.Code)
	}
	// Disable with an old agent: always allowed.
	if rec := postCellgw(t, s, admin, n.ID, false); rec.Code != http.StatusOK {
		t.Fatalf("disable with old agent: code = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	// New agent: enable succeeds.
	setVersion("v0.25.0")
	if rec := postCellgw(t, s, admin, n.ID, true); rec.Code != http.StatusOK {
		t.Fatalf("new agent enable: code = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	// The GET view reports the agent verdict for the card's warning.
	setVersion("v0.24.0")
	req := newTestRequest("GET", fmt.Sprintf("/api/nodes/%d/cellgw", n.ID), nil)
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get view: %d %s", rec.Code, rec.Body.String())
	}
	var view struct {
		AgentVersion string `json:"agent_version"`
		AgentOK      bool   `json:"agent_ok"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.AgentVersion != "v0.24.0" || view.AgentOK {
		t.Fatalf("view agent fields = %+v, want v0.24.0 / agent_ok=false", view)
	}
}

// M4: the restore-exit endpoint exists, validates state, and accepts
// for an enabled node (frame push to an offline agent is a no-op).
func TestCellgwRestoreExitAPI(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n, err := db.CreateNode(d, "restore-node", "", "tok-restore")
	if err != nil {
		t.Fatal(err)
	}
	post := func() *httptest.ResponseRecorder {
		req := newTestRequest("POST", fmt.Sprintf("/api/nodes/%d/cellgw/restore-exit", n.ID), nil)
		req.AddCookie(admin)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec
	}
	// Not configured: 400, nothing to restore.
	if rec := post(); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured restore: code = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	// Configured + enabled: 200.
	if err := db.SetCellgwConfig(d, n.ID, true, string(cellgwTestConfigJSON(t))); err != nil {
		t.Fatal(err)
	}
	if rec := post(); rec.Code != http.StatusOK {
		t.Fatalf("enabled restore: code = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
}
