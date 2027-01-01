package server

// Regression test for the admin "user topology" switch
// (user_topology_enabled, default on): when the admin turns it off, the
// user portal loses the topology entry flag, the user topology API refuses
// with 403, and the admin side plus other user features stay untouched.
// Toggling is effective immediately (the gate reads the setting per
// request).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nft/internal/db"
)

func topoGateDo(t *testing.T, s *Server, method, path string, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := newTestRequest(method, path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func TestUserTopologyGate(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	_, user := loginAsUser(t, d, 10)

	// Default (setting never stored): enabled everywhere.
	if !s.userTopologyEnabled() {
		t.Fatal("default userTopologyEnabled = false, want true")
	}
	if rec := topoGateDo(t, s, "GET", "/api/my/topology", user, ""); rec.Code != http.StatusOK {
		t.Fatalf("default user topology: %d %s", rec.Code, rec.Body.String())
	}
	if rec := topoGateDo(t, s, "GET", "/api/my/subscribe", user, ""); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"user_topology_enabled":true`) {
		t.Fatalf("default subscribe flag: %d %s", rec.Code, rec.Body.String())
	}

	// Admin turns it off through the real settings surface.
	rec := topoGateDo(t, s, "POST", "/api/settings", admin, `{"autoswitch":{"user_topology_enabled":false}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save settings (off): %d %s", rec.Code, rec.Body.String())
	}
	if v, _ := db.GetSetting(d, "user_topology_enabled"); v != "0" {
		t.Fatalf("stored user_topology_enabled = %q, want 0", v)
	}
	rec = topoGateDo(t, s, "GET", "/api/settings", admin, "")
	var view struct {
		Autoswitch map[string]any `json:"autoswitch"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Autoswitch["user_topology_enabled"] != false {
		t.Fatalf("settings view user_topology_enabled = %v, want false", view.Autoswitch["user_topology_enabled"])
	}

	// User side: topology API refuses, subscribe flag flips, other user
	// features keep working, admin topology untouched.
	if rec := topoGateDo(t, s, "GET", "/api/my/topology", user, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("disabled user topology: %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := topoGateDo(t, s, "GET", "/api/my/subscribe", user, ""); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"user_topology_enabled":false`) {
		t.Fatalf("disabled subscribe flag: %d %s", rec.Code, rec.Body.String())
	}
	if rec := topoGateDo(t, s, "GET", "/api/my/rules", user, ""); rec.Code != http.StatusOK {
		t.Fatalf("user rules while topology off: %d %s", rec.Code, rec.Body.String())
	}
	if rec := topoGateDo(t, s, "GET", "/api/topology", admin, ""); rec.Code != http.StatusOK {
		t.Fatalf("admin topology while off: %d %s", rec.Code, rec.Body.String())
	}

	// Admin turns it back on: user side recovers immediately.
	rec = topoGateDo(t, s, "POST", "/api/settings", admin, `{"autoswitch":{"user_topology_enabled":true}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save settings (on): %d %s", rec.Code, rec.Body.String())
	}
	if rec := topoGateDo(t, s, "GET", "/api/my/topology", user, ""); rec.Code != http.StatusOK {
		t.Fatalf("re-enabled user topology: %d %s", rec.Code, rec.Body.String())
	}
}
