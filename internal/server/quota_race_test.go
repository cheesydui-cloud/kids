package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"nft/internal/db"
)

// TestMyCreateRuleQuotaRace (audit C1): many parallel rule creates for
// one user must land EXACTLY at the quota — the old count-then-act
// check (count outside the transaction) let concurrent creators all
// observe the same pre-limit count and overshoot. The widened window
// here is 24 simultaneous creators against a limit of 5 (and 3 for the
// per-node grant): every loser must get a 409 and the database must
// hold exactly the limit.
func TestMyCreateRuleQuotaRace(t *testing.T) {
	const creators = 24
	run := func(t *testing.T, globalLimit, grantLimit, want int) {
		d := openDB(t)
		s := newServer(t, d)
		uid, cookie := loginAsUser(t, d, globalLimit)
		n, err := db.CreateNode(d, "race-node", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateNodeRelayHost(d, n.ID, "203.0.113.5"); err != nil {
			t.Fatal(err)
		}
		if err := db.GrantNode(d, uid, n.ID, grantLimit, 0); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		codes := make([]int, creators)
		for i := 0; i < creators; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				// userJSON is unusable here (it Fatalf's on non-200 and
				// cannot run off the test goroutine); issue the request
				// directly and keep only the status code.
				b, _ := json.Marshal(map[string]any{
					"node_id": n.ID,
					"name":    fmt.Sprintf("race-%d", i),
					"proto":   "tcp",
					"exit":    "203.0.113.10:443",
				})
				req := newTestRequest("POST", "/api/my/rules", bytes.NewReader(b))
				req.AddCookie(cookie)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				s.Router().ServeHTTP(rec, req)
				codes[i] = rec.Code
			}(i)
		}
		wg.Wait()
		ok, conflict := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusOK:
				ok++
			case http.StatusConflict:
				conflict++
			default:
				t.Fatalf("unexpected status %d among results %v", c, codes)
			}
		}
		if ok != want || conflict != creators-want {
			t.Fatalf("global=%d grant=%d: ok=%d conflict=%d, want ok=%d conflict=%d",
				globalLimit, grantLimit, ok, conflict, want, creators-want)
		}
		total, err := db.CountRulesForUser(d, uid)
		if err != nil {
			t.Fatal(err)
		}
		if total != want {
			t.Fatalf("rules in db = %d, want exactly %d", total, want)
		}
	}
	t.Run("global quota binds", func(t *testing.T) { run(t, 5, 100, 5) })
	t.Run("per-node grant binds", func(t *testing.T) { run(t, 100, 3, 3) })
}
