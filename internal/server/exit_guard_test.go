package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"nft/internal/db"
)

// Save-time destination guard (audit A1/A2): the four rule create/update
// endpoints validate the exit against the shared netguard policy, tiered
// by the caller's role. Hostname cases run through the exitLookupIP seam.
func TestExitGuardSaveValidation(t *testing.T) {
	origLookup := exitLookupIP
	defer func() { exitLookupIP = origLookup }()
	exitLookupIP = func(host string) ([]net.IP, error) {
		switch host {
		case "pub.example":
			return []net.IP{net.ParseIP("203.0.113.20")}, nil
		case "flip.example":
			return []net.IP{net.ParseIP("203.0.113.20"), net.ParseIP("192.168.0.1")}, nil
		case "fliplo.example":
			return []net.IP{net.ParseIP("203.0.113.20"), net.ParseIP("127.0.0.1")}, nil
		case "lan.example":
			return []net.IP{net.ParseIP("192.168.0.1")}, nil
		}
		return nil, errors.New("no such host")
	}

	d := openDB(t)
	g, _ := db.CreateNode(d, "edge", "https://p", "t1")
	_ = db.UpdateNodeRelayHost(d, g.ID, "203.0.113.1")
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	uid, userCookie := loginAsUser(t, d, 10)
	_ = db.GrantNode(d, uid, g.ID, 5, 0)

	post := func(cookie *http.Cookie, path, exit string) int {
		body, _ := json.Marshal(map[string]any{
			"node_id": g.ID, "name": "r", "proto": "tcp", "exit": exit,
		})
		req := newTestRequest("POST", path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec.Code
	}

	// Admin endpoint (/api/rules): loopback and metadata refused even
	// for admins; private allowed (incl. a hostname whose answers mix
	// public and private); a hostname with a loopback sibling answer
	// refused (rebinding shape); unresolvable refused (fail-closed).
	adminCases := map[string]int{
		"127.0.0.1:22":        http.StatusBadRequest,
		"169.254.169.254:80":  http.StatusBadRequest,
		"192.168.1.1:443":     http.StatusOK,
		"203.0.113.9:443":     http.StatusOK,
		"pub.example:443":     http.StatusOK,
		"flip.example:443":    http.StatusOK,
		"fliplo.example:443":  http.StatusBadRequest,
		"lan.example:443":     http.StatusOK,
		"missing.example:443": http.StatusBadRequest,
	}
	for exit, want := range adminCases {
		if got := post(admin, "/api/rules", exit); got != want {
			t.Errorf("admin create exit %q: got %d, want %d", exit, got, want)
		}
	}

	// User endpoint (/api/my/rules): private refused in every form.
	userCases := map[string]int{
		"127.0.0.1:22":       http.StatusBadRequest,
		"192.168.1.1:443":    http.StatusBadRequest,
		"10.0.0.1:443":       http.StatusBadRequest,
		"lan.example:443":    http.StatusBadRequest,
		"flip.example:443":   http.StatusBadRequest,
		"fliplo.example:443": http.StatusBadRequest,
		"203.0.113.9:443":    http.StatusOK,
		"pub.example:443":    http.StatusOK,
	}
	for exit, want := range userCases {
		if got := post(userCookie, "/api/my/rules", exit); got != want {
			t.Errorf("user create exit %q: got %d, want %d", exit, got, want)
		}
	}
}

// The rules the panel pushes to an agent mark exactly the last hop as
// GuardExit, with AllowPrivate following the owner's role (audit A1).
func TestBuildRulesGuardFlags(t *testing.T) {
	d := openDB(t)
	a, _ := db.CreateNode(d, "a", "https://p", "t1")
	b, _ := db.CreateNode(d, "b", "https://p", "t2")
	_ = db.UpdateNodeRelayHost(d, a.ID, "203.0.113.1")
	_ = db.UpdateNodeRelayHost(d, b.ID, "203.0.113.2")
	adminID, _ := db.CreateUser(d, "boss", "h", "admin")
	userID, _ := db.CreateUser(d, "peon", "h", "user")

	mk := func(owner int64, exit string) int64 {
		tx, err := d.Begin()
		if err != nil {
			t.Fatal(err)
		}
		r := &db.Rule{NodeID: a.ID, OwnerID: sql.NullInt64{Int64: owner, Valid: true}, Name: "r", Proto: "tcp", ExitHost: exit, ExitPort: 443}
		id, err := db.CreateRule(tx, r)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		r.ID = id
		if _, _, _, err := db.RegenerateRule(tx, r, []db.HopInput{{NodeID: a.ID}, {NodeID: b.ID}}, nil); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	adminRule := mk(adminID, "192.168.9.9")
	userRule := mk(userID, "203.0.113.9")

	for _, nodeID := range []int64{a.ID, b.ID} {
		hops, err := db.ActiveRuleHopsForPush(d, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		rules := buildRules(d, hops)
		for _, nr := range rules {
			isExitHop := nr.RuleID == adminRule || nr.RuleID == userRule
			_ = isExitHop
			wantGuard := false
			if nr.RuleID == adminRule || nr.RuleID == userRule {
				// Only node b carries the exit hop (position 1).
				wantGuard = nodeID == b.ID
			}
			if nr.GuardExit != wantGuard {
				t.Errorf("node %d rule %d: GuardExit=%v want %v", nodeID, nr.RuleID, nr.GuardExit, wantGuard)
			}
			if nr.GuardExit {
				wantPriv := nr.RuleID == adminRule
				if nr.AllowPrivate != wantPriv {
					t.Errorf("rule %d: AllowPrivate=%v want %v", nr.RuleID, nr.AllowPrivate, wantPriv)
				}
			}
		}
	}
}
