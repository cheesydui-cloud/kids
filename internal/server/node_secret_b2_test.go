package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"nft/internal/db"
	"nft/internal/wsproto"
)

// TestLookupNodeBySecretHashedStorage (audit B1): nodes created with a
// plaintext token authenticate by that token even though only its hash
// is stored; the stored value itself must NOT work as a credential.
func TestLookupNodeBySecretHashedStorage(t *testing.T) {
	d := openDB(t)
	n, err := db.CreateNode(d, "edge-hash", "", "tok-plain-123")
	if err != nil {
		t.Fatal(err)
	}
	if n.Secret != db.HashToken("tok-plain-123") {
		t.Fatalf("stored secret should be the hash, got %q", n.Secret)
	}
	got, err := lookupNodeBySecret(d, "tok-plain-123")
	if err != nil || got == nil || got.ID != n.ID {
		t.Fatalf("lookup by plaintext: node=%v err=%v", got, err)
	}
	if got, _ := lookupNodeBySecret(d, db.HashToken("tok-plain-123")); got != nil {
		t.Fatal("the stored hash itself must not authenticate")
	}
	if got, _ := lookupNodeBySecret(d, "tok-wrong"); got != nil {
		t.Fatal("wrong token must not authenticate")
	}
}

// TestResetTokenKicksLiveConnection (audit C6 + B1): resetting a node's
// token drops its live agent connection immediately and the old token
// stops authenticating; the reset response carries the new token once.
func TestResetTokenKicksLiveConnection(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n, err := db.CreateNode(d, "edge-kick", "", "tok-before-reset")
	if err != nil {
		t.Fatal(err)
	}

	// Connect a fake agent to the server's hub and complete the hello.
	wsSrv := httptest.NewServer(s.Router())
	defer wsSrv.Close()
	url := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/v1/agents"
	c, _, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	hp, _ := json.Marshal(wsproto.Hello{NodeToken: "tok-before-reset", AgentVersion: "v9", OS: "linux", Arch: "amd64"})
	sendJSON(t, c, wsproto.Envelope{Type: wsproto.TypeHello, ID: "1", Payload: hp})
	env := recvEnvelope(t, c)
	if env.Type != wsproto.TypeHelloAck {
		t.Fatalf("expected hello_ack, got %s", env.Type)
	}
	if !s.Hub.IsOnline(n.ID) {
		t.Fatal("agent should be connected after hello")
	}

	// Reset the token through the API.
	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/reset-token", n.ID), nil)
	if rec.Code != 200 {
		t.Fatalf("reset-token: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Secret == "" || resp.Secret == "tok-before-reset" {
		t.Fatalf("reset response should carry the fresh secret once: %v %s", err, rec.Body.String())
	}

	// The live connection is dropped.
	deadline := time.Now().Add(3 * time.Second)
	for s.Hub.IsOnline(n.ID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if s.Hub.IsOnline(n.ID) {
		t.Fatal("hub still reports the node connected after token reset")
	}
	// The socket must be closed by the server: reads fail from now on
	// (drain any frame that was already in flight first).
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			break
		}
	}

	// Old token dead, new token live.
	if got, _ := lookupNodeBySecret(d, "tok-before-reset"); got != nil {
		t.Fatal("old token still authenticates after reset")
	}
	if got, err := lookupNodeBySecret(d, resp.Secret); err != nil || got == nil || got.ID != n.ID {
		t.Fatalf("new token does not authenticate: %v", err)
	}
}

// TestCreateNodeReturnsOneTimeSecret (audit B1): the create response
// carries the plaintext exactly once; the detail view never does.
func TestCreateNodeReturnsOneTimeSecret(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	rec := doJSON(t, s, admin, "POST", "/api/nodes", map[string]any{"name": "edge-once"})
	if rec.Code != 200 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Node struct {
			ID int64 `json:"id"`
		} `json:"node"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Secret == "" || created.Node.ID == 0 {
		t.Fatalf("create response missing one-time secret: %s", rec.Body.String())
	}
	rec = doJSON(t, s, admin, "GET", fmt.Sprintf("/api/nodes/%d", created.Node.ID), nil)
	if strings.Contains(rec.Body.String(), created.Secret) {
		t.Fatalf("node detail leaked the secret: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"secret_hashed":true`) {
		t.Fatalf("node detail should report secret_hashed=true: %s", rec.Body.String())
	}
}

// doJSON issues an authenticated JSON request against the test server.
// (Shared helper; it lived in a cellgw test file until the gateway was
// retired in v0.25.24 — kept because audit tests use it.)
func doJSON(t *testing.T, s *Server, admin *http.Cookie, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(buf)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := newTestRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}
