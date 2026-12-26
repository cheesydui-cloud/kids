package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nft/internal/db"
)

func callAPI(t *testing.T, s *Server, cookie *http.Cookie, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := newTestRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

// Audit A7: with the PRODUCTION alert client, a webhook pointing at
// loopback is refused by the guarded dial.
func TestAlertWebhookGuardBlocksLocal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	ev := makeAlert("offline", &db.Node{ID: 9, Name: "jp"}, "10.0.0.9", "", time.Now().Unix())
	err := postAlertWebhook(context.Background(), srv.URL, ev)
	if err == nil {
		t.Fatal("webhook to a loopback target must be refused by the guarded dial")
	}
	if !strings.Contains(err.Error(), "alert target") {
		t.Fatalf("error should come from the guard, got: %v", err)
	}
}

// Audit B4: the user's own views must not contain the admin note,
// while the admin full view keeps it.
func TestSelfViewHidesAdminNote(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 10)
	if _, err := d.Exec(`UPDATE users SET admin_note=? WHERE id=?`, "内部备注：欠费风险", uid); err != nil {
		t.Fatal(err)
	}
	u, err := db.GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := apiUserSelfView(u)["admin_note"]; ok {
		t.Fatal("/api/me view must not contain admin_note")
	}
	if got := apiUserFullView(u)["admin_note"]; got != "内部备注：欠费风险" {
		t.Fatalf("admin full view must keep admin_note, got %v", got)
	}
}

// Audit E5: settings endpoints must 404 a target that does not exist
// instead of reporting success.
func TestSetPerNodeQuota404(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 10)
	n, _ := db.CreateNode(d, "e5-node", "", "")
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	// uid has NO grant on this node: the UPDATE matches nothing.
	rec := callAPI(t, s, admin, http.MethodPost,
		"/api/users/"+itoa(uid)+"/nodes/"+itoa(n.ID)+"/quota",
		map[string]any{"traffic_quota_bytes": 123})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("quota for a nonexistent grant: status = %d, want 404 (body %s)", rec.Code, rec.Body.String())
	}
}

// Audit C8: disabling a user deletes their sessions, so re-enabling
// cannot resurrect them.
func TestDisableUserDeletesSessions(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 10)
	if _, err := d.Exec(`INSERT INTO sessions(token, user_id, created_at, expires_at) VALUES(?,?,?,?)`,
		db.HashToken("c8-session"), uid, time.Now().Unix(), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	rec := callAPI(t, s, admin, http.MethodPost, "/api/users/"+itoa(uid)+"/toggle", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle: %d %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id=?`, uid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("sessions after disable = %d, want 0", n)
	}
}

// Audit E4: creating a user with an unparseable expiry fails 400 and
// creates nothing (previously: 200 with a never-expiring account).
func TestCreateUserBadExpiry(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	rec := callAPI(t, s, admin, http.MethodPost, "/api/users", map[string]any{
		"username": "badexpiry", "password": "pw123456", "role": "user", "expires_at": "next friday",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad expiry: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM users WHERE username='badexpiry'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("no user may be created when the expiry is invalid")
	}
}

// Audit E6: an absurd traffic quota or rate is refused, not
// wrapped/clamped into "unlimited".
func TestUpdateProfileQuotaBounds(t *testing.T) {
	d := openDB(t)
	uid, _ := loginAsUser(t, d, 10)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	rec := callAPI(t, s, admin, http.MethodPatch, "/api/users/"+itoa(uid)+"/profile", map[string]any{
		"traffic_quota_gb": 1e12, "billing_rate": 1.0,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("absurd quota: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	rec = callAPI(t, s, admin, http.MethodPatch, "/api/users/"+itoa(uid)+"/profile", map[string]any{
		"traffic_quota_gb": 10.0, "billing_rate": 5000.0,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("absurd rate: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
}

// Audit A4: the WS rule channel validates exits like the HTTP path.
func TestWSRuleExitValidation(t *testing.T) {
	if err := validateWSRuleExit("127.0.0.1", 22, "user"); err == nil {
		t.Fatal("loopback exit for a plain user must be refused")
	}
	if err := validateWSRuleExit("127.0.0.1", 22, "admin"); err == nil {
		t.Fatal("loopback exit must be refused even for admins")
	}
	if err := validateWSRuleExit("192.168.1.1", 8080, "admin"); err != nil {
		t.Fatalf("admin private exit should pass: %v", err)
	}
	if err := validateWSRuleExit("bad host!", 80, "user"); err == nil {
		t.Fatal("malformed host must be refused")
	}
	if err := validateWSRuleExit("example.com", 0, "user"); err == nil {
		t.Fatal("port 0 must be refused")
	}
}

// Audit B6: the request log path redacts the cellgw profile token.
func TestRequestLogPathRedactsCellgwToken(t *testing.T) {
	got := requestLogPath("/api/cellgw/profile/0123456789abcdef")
	if strings.Contains(got, "0123456789abcdef") {
		t.Fatalf("profile token leaked into log path: %s", got)
	}
}
