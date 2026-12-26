package server

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nft/internal/db"
)

// A node's WS secret is the only credential an agent presents, so it must never
// reach a user-facing response. It stays available on the admin node-detail
// endpoint (needed for the install command).
func TestNodeSecretNotLeakedToUser(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)

	const secret = "super-secret-node-token-abc123"
	n, _ := db.CreateNode(d, "leaky", "https://p", secret)
	_ = db.UpdateNodeRelayHost(d, n.ID, "1.1.1.1")

	uid, cookie := loginAsUser(t, d, 10)
	_ = db.GrantNode(d, uid, n.ID, 5, 0)

	for _, path := range []string{"/api/my", "/api/my/rules"} {
		req := newTestRequest("GET", path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("%s leaked node secret in response body", path)
		}
	}

	// Since v0.25.16 (audit B1) node secrets are hash-only at rest: not
	// even the admin detail may contain the plaintext — the value is
	// shown exactly once, in the create/reset response. The detail
	// reports secret_hashed=true and an empty secret.
	admin := loginAsAdmin(t, d)
	req := newTestRequest("GET", fmt.Sprintf("/api/nodes/%d", n.ID), nil)
	req.AddCookie(admin)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	body := rec.Body.String()
	if strings.Contains(body, secret) {
		t.Errorf("admin node detail must NOT contain the plaintext secret, body=%s", body)
	}
	if !strings.Contains(body, `"secret_hashed":true`) {
		t.Errorf("admin node detail should report secret_hashed=true, body=%s", body)
	}
}

// probe through a node requires the caller to have access to that node, so it
// can't be used as a scanning proxy. The node-less (panel-dials) branch is
// admin-only.
func TestProbeNodeAuthorization(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)

	n, _ := db.CreateNode(d, "probe-node", "https://p", "sekret")
	_ = db.UpdateNodeRelayHost(d, n.ID, "203.0.113.1")
	granted, grantedCookie := loginAsUser(t, d, 10)
	_ = db.GrantNode(d, granted, n.ID, 5, 0)
	_, otherCookie := loginAsUser(t, d, 10)
	adminCookie := loginAsAdmin(t, d)

	// Seed a rule owned by the granted user exiting via this node, so
	// the "own exit" probe target below exists (audit A3: a non-admin
	// may only probe exits of their own rules on the node).
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	gr := &db.Rule{NodeID: n.ID, OwnerID: sql.NullInt64{Int64: granted, Valid: true}, Name: "mine", Proto: "tcp", ExitHost: "203.0.113.9", ExitPort: 443}
	rid, err := db.CreateRule(tx, gr)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	gr.ID = rid
	if _, _, _, err := db.RegenerateRule(tx, gr, []db.HopInput{{NodeID: n.ID}}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	probe := func(cookie *http.Cookie, node, target string) int {
		url := "/api/probe?target=" + target
		if node != "" {
			url += "&node=" + node
		}
		req := newTestRequest("GET", url, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec.Code
	}

	nodeParam := fmt.Sprintf("%d", n.ID)
	if code := probe(otherCookie, nodeParam, "127.0.0.1:9"); code != http.StatusForbidden {
		t.Errorf("non-granted user probing node: want 403, got %d", code)
	}
	// Granted but arbitrary target: no longer allowed (A3) — a grant
	// alone must not make the node a general-purpose scanner.
	if code := probe(grantedCookie, nodeParam, "127.0.0.1:9"); code != http.StatusForbidden {
		t.Errorf("granted user probing arbitrary target: want 403, got %d", code)
	}
	// Granted and the target is their own rule's exit on this node.
	if code := probe(grantedCookie, nodeParam, "203.0.113.9:443"); code == http.StatusForbidden {
		t.Errorf("granted user probing own exit: want non-403, got 403")
	}
	if code := probe(adminCookie, nodeParam, "127.0.0.1:9"); code == http.StatusForbidden {
		t.Errorf("admin probing node: want non-403, got 403")
	}
	// node-less panel dial: admin only.
	if code := probe(grantedCookie, "", "127.0.0.1:9"); code != http.StatusForbidden {
		t.Errorf("non-admin node-less probe: want 403, got %d", code)
	}
	if code := probe(adminCookie, "", "127.0.0.1:9"); code == http.StatusForbidden {
		t.Errorf("admin node-less probe: want non-403, got 403")
	}
}

// Session and API tokens are stored as SHA-256 hashes; the plaintext returned to
// the client is never what sits in the DB, yet lookups by plaintext still work.
func TestBearerTokensHashedAtRest(t *testing.T) {
	d := openDB(t)
	uid, err := db.CreateUser(d, "hashme", "x", "user")
	if err != nil {
		t.Fatal(err)
	}

	tok, err := db.CreateSession(d, uid, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	_ = d.QueryRow(`SELECT token FROM sessions WHERE user_id=?`, uid).Scan(&stored)
	if stored == tok {
		t.Error("session token stored in plaintext")
	}
	if stored != db.HashToken(tok) {
		t.Error("session token not stored as its SHA-256 hash")
	}
	if u, err := db.GetSessionUser(d, tok); err != nil || u == nil || u.ID != uid {
		t.Errorf("GetSessionUser by plaintext failed: %v", err)
	}

	apiTok, err := db.CreateAPIToken(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	var storedAPI, prefix string
	_ = d.QueryRow(`SELECT token, token_prefix FROM api_tokens WHERE user_id=?`, uid).Scan(&storedAPI, &prefix)
	if storedAPI == apiTok {
		t.Error("api token stored in plaintext")
	}
	if storedAPI != db.HashToken(apiTok) {
		t.Error("api token not stored as its SHA-256 hash")
	}
	if prefix != apiTok[:8] {
		t.Errorf("token_prefix = %q, want %q", prefix, apiTok[:8])
	}
	if u, _, err := db.GetUserByAPIToken(d, apiTok); err != nil || u.ID != uid {
		t.Errorf("GetUserByAPIToken by plaintext failed: %v", err)
	}
}

func TestExtractIPUsesRightmostUntrustedForwardedFor(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "172.17.0.1:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 8.8.8.8, 10.0.0.1")
	if got := extractIP(r); got != "8.8.8.8" {
		t.Fatalf("rightmost untrusted hop = %s, want 8.8.8.8", got)
	}

	r.Header.Set("X-Forwarded-For", "9.9.9.9")
	r.Header.Set("X-Real-IP", "1.1.1.1")
	if got := extractIP(r); got != "9.9.9.9" {
		t.Fatalf("X-Forwarded-For should win over X-Real-IP, got %s", got)
	}

	r.Header.Del("X-Forwarded-For")
	if got := extractIP(r); got != "1.1.1.1" {
		t.Fatalf("X-Real-IP = %s, want 1.1.1.1", got)
	}
	r.Header.Set("X-Real-IP", "192.168.1.1")
	if got := extractIP(r); got != "172.17.0.1" {
		t.Fatalf("trusted X-Real-IP should be ignored, got %s", got)
	}
}

func TestExtractIPIgnoresForwardedForFromPublicPeer(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "203.0.113.9:443"
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 8.8.8.8")
	r.Header.Set("X-Real-IP", "9.9.9.9")
	if got := extractIP(r); got != "203.0.113.9" {
		t.Fatalf("public peer = %s, want 203.0.113.9", got)
	}
}

func TestLoginClientIPIgnoresForwardedFor(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	r.RemoteAddr = "203.0.113.8:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	r.Header.Set("X-Real-IP", "8.8.8.8")
	if got := clientIP(r); got != "203.0.113.8" {
		t.Fatalf("clientIP = %s, want the socket address", got)
	}
}

func TestSecurityHeadersAndHealthz(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	req := newTestRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d body=%s", rec.Code, rec.Body.String())
	}
	for k, want := range map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
		"Content-Security-Policy": "frame-ancestors 'none'",
		"Permissions-Policy":      "camera=(), microphone=(), geolocation=()",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}

	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed db status=%d", rec.Code)
	}
	body := rec.Body.String()
	if body != "db unavailable\n" {
		t.Fatalf("healthz body = %q", body)
	}
	if strings.Contains(strings.ToLower(body), "sql") {
		t.Fatalf("healthz leaked a database error: %s", body)
	}
}

func TestLoginLimiter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }

	const key = "1.2.3.4\x00admin"
	for i := 0; i < loginMaxFailures-1; i++ {
		l.recordFailure(key)
		if !l.allowed(key) {
			t.Fatalf("locked out too early at failure %d", i+1)
		}
	}
	l.recordFailure(key) // crosses threshold
	if l.allowed(key) {
		t.Fatal("should be locked after reaching threshold")
	}

	// A successful login for a different key must not be affected.
	if !l.allowed("5.6.7.8\x00admin") {
		t.Fatal("unrelated key should be allowed")
	}

	// Lockout expires after the window.
	now = now.Add(loginLockout + time.Second)
	if !l.allowed(key) {
		t.Fatal("should be allowed after lockout expires")
	}

	// A success resets accumulated failures.
	l.recordFailure(key)
	l.recordSuccess(key)
	if _, ok := l.byID[key]; ok {
		t.Fatal("recordSuccess should clear the key")
	}
}
