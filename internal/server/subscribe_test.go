package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"nft/internal/db"
	"nft/internal/landing"
)

func seedSubUser(t *testing.T, d *sql.DB) (uid int64, cookie *http.Cookie, entryNode *db.Node) {
	t.Helper()
	uid, cookie = loginAsUser(t, d, 10)
	n, err := db.CreateNode(d, "gz", "https://p", "sekret")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateNodeRelayHost(d, n.ID, "relay.example"); err != nil {
		t.Fatal(err)
	}
	if err := db.GrantNode(d, uid, n.ID, 5, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.SyncUserLandingExits(d, uid, []db.LandingExitInput{
		{Host: "1.2.3.4", Port: 443, Name: "HK", Protocol: "vless", URI: "vless://uuid@1.2.3.4:443?security=tls&sni=a.com#HK"},
		{Host: "5.6.7.8", Port: 8443, Name: "JP", Protocol: "trojan", URI: "trojan://pass@5.6.7.8:8443?sni=b.com#JP"},
	}, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(d, "node_roles", `{"trojan:5.6.7.8:8443":2}`); err != nil {
		t.Fatal(err)
	}
	createNamedRule(t, d, uid, n.ID, "线路A", "1.2.3.4", 443)
	createNamedRule(t, d, uid, n.ID, "自定义", "9.9.9.9", 1080)
	return uid, cookie, n
}

func createNamedRule(t *testing.T, d *sql.DB, ownerID, nodeID int64, name, exitHost string, exitPort int) int64 {
	t.Helper()
	rl := &db.Rule{
		NodeID:   nodeID,
		OwnerID:  sql.NullInt64{Int64: ownerID, Valid: true},
		Name:     name,
		Proto:    "tcp",
		ExitHost: exitHost,
		ExitPort: exitPort,
	}
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateRule(tx, rl)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	rl.ID = id
	if _, _, _, err := db.RegenerateRule(tx, rl, []db.HopInput{{NodeID: nodeID}}, nil); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSubscribeCollectsRelayAndDirect(t *testing.T) {
	d := openDB(t)
	uid, cookie, _ := seedSubUser(t, d)
	s := newServer(t, d)

	req := newTestRequest("GET", "/api/my/subscribe", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Token    string `json:"token"`
		URIURL   string `json:"uri_url"`
		ClashURL string `json:"clash_url"`
		Items    []struct {
			Kind     string `json:"kind"`
			Name     string `json:"name"`
			URI      string `json:"uri"`
			RuleName string `json:"rule_name"`
			Status   string `json:"status"`
		} `json:"items"`
		Skipped []struct {
			Reason string `json:"reason"`
			Detail string `json:"detail"`
		} `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Token == "" || !strings.Contains(body.URIURL, "/api/v1/sub?token=") {
		t.Fatalf("urls = %+v", body)
	}
	var relay, direct int
	for _, it := range body.Items {
		switch it.Kind {
		case "relay":
			relay++
			if !strings.Contains(it.URI, "relay.example:") {
				t.Errorf("relay uri should use entry host, got %s", it.URI)
			}
			if strings.Contains(it.URI, "1.2.3.4") {
				t.Errorf("relay uri still points at landing: %s", it.URI)
			}
			if it.Status == "" {
				t.Errorf("relay missing status")
			}
			if !strings.Contains(it.Name, "线路A") {
				t.Errorf("relay name should include rule name, got %q", it.Name)
			}
		case "direct":
			direct++
			if !strings.Contains(it.URI, "5.6.7.8:8443") {
				t.Errorf("direct uri should keep landing endpoint, got %s", it.URI)
			}
			if !strings.Contains(it.Name, "JP") {
				t.Errorf("direct name = %q", it.Name)
			}
			if it.Status != "direct" {
				t.Errorf("direct status = %q", it.Status)
			}
		}
	}
	if relay != 1 || direct != 1 {
		t.Fatalf("items relay=%d direct=%d body=%s", relay, direct, rec.Body.String())
	}
	foundCustom := false
	for _, sk := range body.Skipped {
		if sk.Reason == "custom" && sk.Detail == "自定义" {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Fatalf("custom rule should be skipped: %+v", body.Skipped)
	}

	tok := body.Token
	pub := newTestRequest("GET", "/api/v1/sub?token="+tok, nil)
	prec := httptest.NewRecorder()
	s.Router().ServeHTTP(prec, pub)
	if prec.Code != http.StatusOK {
		t.Fatalf("public sub: %d %s", prec.Code, prec.Body.String())
	}
	uris := landing.DecodeSubscription(prec.Body.Bytes())
	if len(uris) != 2 {
		t.Fatalf("decoded uris = %#v", uris)
	}

	cyaml := newTestRequest("GET", "/api/v1/clash.yaml?token="+tok, nil)
	crec := httptest.NewRecorder()
	s.Router().ServeHTTP(crec, cyaml)
	if crec.Code != http.StatusOK {
		t.Fatalf("clash: %d %s", crec.Code, crec.Body.String())
	}
	yml := crec.Body.String()
	if !strings.Contains(yml, "type: vless") || !strings.Contains(yml, "type: trojan") {
		t.Fatalf("clash yaml missing proxies:\n%s", yml)
	}
	if !strings.Contains(yml, "relay.example") || !strings.Contains(yml, "5.6.7.8") {
		t.Fatalf("clash yaml endpoints:\n%s", yml)
	}

	_ = uid
}

func TestSubscribeUserinfoUsesBillingRate(t *testing.T) {
	d := openDB(t)
	uid, cookie, _ := seedSubUser(t, d)
	// The subscription header reads cycle_billed. That column is the scaled
	// figure; the JSON field below still reports the raw traffic_used_bytes.
	if _, err := d.Exec(`UPDATE users SET traffic_used_bytes=?, cycle_billed=?, traffic_quota_bytes=?, billing_rate=?, expires_at=? WHERE id=?`,
		1000, 2000, 10_000, 2.0, int64(1_800_000_000), uid); err != nil {
		t.Fatal(err)
	}
	s := newServer(t, d)

	req := newTestRequest("GET", "/api/my/subscribe", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Token   string `json:"token"`
		Account struct {
			Used int64   `json:"traffic_used_bytes"`
			Rate float64 `json:"billing_rate"`
		} `json:"account"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Account.Used != 1000 || body.Account.Rate != 2 {
		t.Fatalf("account used/rate = %d/%g", body.Account.Used, body.Account.Rate)
	}

	pub := newTestRequest("GET", "/api/v1/sub?token="+body.Token, nil)
	prec := httptest.NewRecorder()
	s.Router().ServeHTTP(prec, pub)
	if prec.Code != http.StatusOK {
		t.Fatalf("public sub: %d %s", prec.Code, prec.Body.String())
	}
	info := prec.Header().Get("Subscription-Userinfo")
	want := "upload=0; download=2000; total=10000; expire=1800000000"
	if info != want {
		t.Fatalf("userinfo = %q, want %q", info, want)
	}

	cyaml := newTestRequest("GET", "/api/v1/clash.yaml?token="+body.Token, nil)
	crec := httptest.NewRecorder()
	s.Router().ServeHTTP(crec, cyaml)
	if crec.Header().Get("Subscription-Userinfo") != want {
		t.Fatalf("clash userinfo = %q, want %q", crec.Header().Get("Subscription-Userinfo"), want)
	}
}

func TestSubscribeRotateInvalidatesOldURL(t *testing.T) {
	d := openDB(t)
	_, cookie, _ := seedSubUser(t, d)
	s := newServer(t, d)

	req := newTestRequest("GET", "/api/my/subscribe", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	var first struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &first)
	if first.Token == "" {
		t.Fatal("no token")
	}

	rot := newTestRequest("POST", "/api/my/subscribe/rotate", nil)
	rot.AddCookie(cookie)
	rrec := httptest.NewRecorder()
	s.Router().ServeHTTP(rrec, rot)
	if rrec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", rrec.Code, rrec.Body.String())
	}
	var second struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rrec.Body.Bytes(), &second)
	if second.Token == "" || second.Token == first.Token {
		t.Fatalf("token not rotated: %q -> %q", first.Token, second.Token)
	}

	old := newTestRequest("GET", "/api/v1/sub?token="+first.Token, nil)
	orec := httptest.NewRecorder()
	s.Router().ServeHTTP(orec, old)
	if orec.Code != http.StatusUnauthorized {
		t.Fatalf("old token still works: %d %s", orec.Code, orec.Body.String())
	}

	fresh := newTestRequest("GET", "/api/v1/sub?token="+second.Token, nil)
	frec := httptest.NewRecorder()
	s.Router().ServeHTTP(frec, fresh)
	if frec.Code != http.StatusOK {
		t.Fatalf("new token rejected: %d %s", frec.Code, frec.Body.String())
	}
}

func TestSubscribePacksEveryLandingRule(t *testing.T) {
	d := openDB(t)
	uid, cookie, n := seedSubUser(t, d)
	if _, _, err := db.SyncUserLandingExits(d, uid, []db.LandingExitInput{
		{Host: "1.2.3.4", Port: 443, Name: "HK", Protocol: "vless", URI: "vless://uuid@1.2.3.4:443?security=tls&sni=a.com#HK"},
		{Host: "5.6.7.8", Port: 8443, Name: "JP", Protocol: "trojan", URI: "trojan://pass@5.6.7.8:8443?sni=b.com#JP"},
		{Host: "8.8.8.8", Port: 443, Name: "SG", Protocol: "ss", URI: "ss://YWVzLTI1Ni1nY206cGFzcw==@8.8.8.8:443#SG"},
	}, "", ""); err != nil {
		t.Fatal(err)
	}
	// JP stays ROLE_DIRECT; SG is a second landing-matched rule.
	if err := db.SetSetting(d, "node_roles", `{"trojan:5.6.7.8:8443":2}`); err != nil {
		t.Fatal(err)
	}
	createNamedRule(t, d, uid, n.ID, "线路B", "8.8.8.8", 443)
	s := newServer(t, d)

	req := newTestRequest("GET", "/api/my/subscribe", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Token string `json:"token"`
		Items []struct {
			Kind     string `json:"kind"`
			URI      string `json:"uri"`
			RuleName string `json:"rule_name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var relay, direct int
	rules := map[string]bool{}
	for _, it := range body.Items {
		switch it.Kind {
		case "relay":
			relay++
			rules[it.RuleName] = true
			if !strings.Contains(it.URI, "relay.example:") {
				t.Errorf("relay uri should use entry host, got %s", it.URI)
			}
		case "direct":
			direct++
		}
	}
	if relay != 2 || direct != 1 {
		t.Fatalf("items relay=%d direct=%d body=%s", relay, direct, rec.Body.String())
	}
	if !rules["线路A"] || !rules["线路B"] {
		t.Fatalf("missing landing rules in items: %+v", rules)
	}

	cyaml := newTestRequest("GET", "/api/v1/clash.yaml?token="+body.Token, nil)
	crec := httptest.NewRecorder()
	s.Router().ServeHTTP(crec, cyaml)
	if crec.Code != http.StatusOK {
		t.Fatalf("clash: %d %s", crec.Code, crec.Body.String())
	}
	yml := crec.Body.String()
	if strings.Count(yml, "server: relay.example") < 2 {
		t.Fatalf("clash yaml should pack both relay entries:\n%s", yml)
	}
	if !strings.Contains(yml, "type: vless") || !strings.Contains(yml, "type: ss") || !strings.Contains(yml, "type: trojan") {
		t.Fatalf("clash yaml missing proxy types:\n%s", yml)
	}
	if !strings.Contains(yml, "5.6.7.8") {
		t.Fatalf("clash yaml missing direct landing:\n%s", yml)
	}
}

func TestClashYAMLFiltersOneNode(t *testing.T) {
	d := openDB(t)
	_, cookie, _ := seedSubUser(t, d)
	s := newServer(t, d)

	req := newTestRequest("GET", "/api/my/subscribe", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Token string `json:"token"`
		Items []struct {
			Name    string `json:"name"`
			Kind    string `json:"kind"`
			ClashOK bool   `json:"clash_ok"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var relayName, directName string
	for _, it := range body.Items {
		if !it.ClashOK {
			t.Fatalf("expected clash yaml for %s", it.Name)
		}
		switch it.Kind {
		case "relay":
			relayName = it.Name
		case "direct":
			directName = it.Name
		}
	}
	if relayName == "" || directName == "" {
		t.Fatalf("names relay=%q direct=%q", relayName, directName)
	}

	one := newTestRequest("GET", "/api/v1/mihomo.yaml?token="+body.Token+"&node="+url.QueryEscape(relayName)+"&download=1", nil)
	orec := httptest.NewRecorder()
	s.Router().ServeHTTP(orec, one)
	if orec.Code != http.StatusOK {
		t.Fatalf("node yaml: %d %s", orec.Code, orec.Body.String())
	}
	yml := orec.Body.String()
	if strings.Count(yml, "type: vless") != 1 || strings.Contains(yml, "type: trojan") {
		t.Fatalf("single-node yaml should keep only the relay:\n%s", yml)
	}
	if !strings.Contains(yml, "server: relay.example") || strings.Contains(yml, "5.6.7.8") {
		t.Fatalf("single-node endpoints:\n%s", yml)
	}
	if !strings.Contains(yml, "name: "+relayName) && !strings.Contains(yml, `name: "`+relayName+`"`) {
		t.Fatalf("yaml missing node name %q:\n%s", relayName, yml)
	}
	disp := orec.Header().Get("Content-Disposition")
	if !strings.Contains(disp, "filename*=") || !strings.Contains(disp, url.PathEscape(relayName)) {
		t.Fatalf("disposition = %q", disp)
	}

	missing := newTestRequest("GET", "/api/v1/clash.yaml?token="+body.Token+"&node="+url.QueryEscape("不存在"), nil)
	mrec := httptest.NewRecorder()
	s.Router().ServeHTTP(mrec, missing)
	if mrec.Code != http.StatusNotFound {
		t.Fatalf("missing node: %d %s", mrec.Code, mrec.Body.String())
	}

	all := newTestRequest("GET", "/api/v1/clash.yaml?token="+body.Token, nil)
	arec := httptest.NewRecorder()
	s.Router().ServeHTTP(arec, all)
	if arec.Code != http.StatusOK {
		t.Fatalf("full clash: %d %s", arec.Code, arec.Body.String())
	}
	full := arec.Body.String()
	if !strings.Contains(full, "type: vless") || !strings.Contains(full, "type: trojan") {
		t.Fatalf("full yaml should still pack every node:\n%s", full)
	}
}

func TestBuildSubDisplayName(t *testing.T) {
	got := buildSubDisplayName("test", "线路A", time.Date(2026, 8, 30, 12, 0, 0, 0, time.Local).Unix(), "relay")
	want := "test-线路A-8月30日"
	if got != want {
		t.Fatalf("relay name = %q, want %q", got, want)
	}
	got = buildSubDisplayName("alice", "HK", 0, "direct")
	if got != "alice-HK" {
		t.Fatalf("direct name = %q", got)
	}
}

func TestSubscribeLatencyCache(t *testing.T) {
	d := openDB(t)
	_, cookie, _ := seedSubUser(t, d)
	s := newServer(t, d)

	req := newTestRequest("GET", "/api/my/subscribe/latency", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("latency: %d %s", rec.Code, rec.Body.String())
	}
	var first struct {
		Cached bool `json:"cached"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Cached {
		t.Fatal("first probe should not be cached")
	}

	req2 := newTestRequest("GET", "/api/my/subscribe/latency", nil)
	req2.AddCookie(cookie)
	rec2 := httptest.NewRecorder()
	s.Router().ServeHTTP(rec2, req2)
	var second struct {
		Cached bool `json:"cached"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if !second.Cached {
		t.Fatal("second probe should hit cache")
	}

	req3 := newTestRequest("GET", "/api/my/subscribe/latency?refresh=1", nil)
	req3.AddCookie(cookie)
	rec3 := httptest.NewRecorder()
	s.Router().ServeHTTP(rec3, req3)
	var third struct {
		Cached bool `json:"cached"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &third); err != nil {
		t.Fatal(err)
	}
	if third.Cached {
		t.Fatal("refresh=1 should bypass cache")
	}
}

func TestSubscribeLatencyEndpoint(t *testing.T) {
	d := openDB(t)
	_, cookie, _ := seedSubUser(t, d)
	s := newServer(t, d)

	req := newTestRequest("GET", "/api/my/subscribe/latency", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("latency: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Target string `json:"target"`
		Items  []struct {
			Kind      string `json:"kind"`
			OK        bool   `json:"ok"`
			LatencyMS int    `json:"latency_ms"`
			Error     string `json:"error"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Target != googleTCPTarget {
		t.Fatalf("target = %q", body.Target)
	}
	var relay, direct int
	for _, it := range body.Items {
		switch it.Kind {
		case "relay":
			relay++
			if it.OK {
				t.Fatalf("relay probe should fail without a live agent: %+v", it)
			}
			if it.Error == "" {
				t.Fatalf("relay probe missing error: %+v", it)
			}
		case "direct":
			direct++
			if it.OK || it.Error == "" {
				t.Fatalf("direct should skip google probe: %+v", it)
			}
		}
	}
	if relay != 1 || direct != 1 {
		t.Fatalf("latency items relay=%d direct=%d body=%s", relay, direct, rec.Body.String())
	}
}

func TestSubscribeRejectsMissingToken(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	req := newTestRequest("GET", "/api/v1/sub", nil)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d", rec.Code)
	}
}

func TestSubscribeQuotaExplainsWhyEntryIsDead(t *testing.T) {
	d := openDB(t)
	uid, cookie, n := seedSubUser(t, d)
	if _, err := d.Exec(`UPDATE users SET traffic_quota_bytes=100, traffic_used_bytes=100, cycle_billed=100 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE nodes SET online=1, last_seen=? WHERE id=?`, time.Now().Unix(), n.ID); err != nil {
		t.Fatal(err)
	}
	s := newServer(t, d)
	req := newTestRequest("GET", "/api/my/subscribe", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []struct {
			Kind        string `json:"kind"`
			BlockReason string `json:"block_reason"`
			BlockText   string `json:"block_text"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var relay bool
	for _, it := range body.Items {
		if it.Kind != "relay" {
			continue
		}
		relay = true
		if it.BlockReason != "quota" {
			t.Fatalf("relay block=%q text=%q", it.BlockReason, it.BlockText)
		}
		if !strings.Contains(it.BlockText, "流量") {
			t.Fatalf("quota text = %q", it.BlockText)
		}
	}
	if !relay {
		t.Fatal("no relay item")
	}
}

func TestUserToggleRuleDropsFromPushAndSubscribe(t *testing.T) {
	d := openDB(t)
	uid, cookie, n := seedSubUser(t, d)
	rules, err := db.ListRulesByUser(d, uid)
	if err != nil || len(rules) == 0 {
		t.Fatalf("rules: %v %d", err, len(rules))
	}
	var landingRule *db.Rule
	for _, rl := range rules {
		if rl.Name == "线路A" {
			landingRule = rl
			break
		}
	}
	if landingRule == nil {
		t.Fatal("missing 线路A")
	}
	s := newServer(t, d)

	tog := newTestRequest("POST", fmt.Sprintf("/api/my/rules/%d/toggle", landingRule.ID), nil)
	tog.AddCookie(cookie)
	trec := httptest.NewRecorder()
	s.Router().ServeHTTP(trec, tog)
	if trec.Code != http.StatusOK {
		t.Fatalf("toggle: %d %s", trec.Code, trec.Body.String())
	}
	got, err := db.GetRule(d, landingRule.ID)
	if err != nil || !got.Disabled {
		t.Fatalf("disabled=%v err=%v", got != nil && got.Disabled, err)
	}
	hops, err := db.ActiveRuleHopsForPush(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hops {
		if h.RuleID == landingRule.ID {
			t.Fatalf("disabled rule still pushed: %+v", h)
		}
	}

	req := newTestRequest("GET", "/api/my/subscribe", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	var body struct {
		Skipped []struct {
			Reason string `json:"reason"`
			Detail string `json:"detail"`
		} `json:"skipped"`
		Rules []struct {
			ID       int64  `json:"id"`
			Disabled bool   `json:"disabled"`
			Block    string `json:"block_reason"`
		} `json:"rules"`
		Items []struct {
			RuleID int64 `json:"rule_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var skipped bool
	for _, sk := range body.Skipped {
		if sk.Reason == "disabled" && sk.Detail == "线路A" {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("disabled rule not skipped: %+v", body.Skipped)
	}
	for _, it := range body.Items {
		if it.RuleID == landingRule.ID {
			t.Fatal("disabled rule still in items")
		}
	}
	var listed bool
	for _, r := range body.Rules {
		if r.ID == landingRule.ID {
			listed = true
			if !r.Disabled || r.Block != "disabled" {
				t.Fatalf("rules row = %+v", r)
			}
		}
	}
	if !listed {
		t.Fatal("disabled rule missing from rules")
	}

	tog2 := newTestRequest("POST", fmt.Sprintf("/api/my/rules/%d/toggle", landingRule.ID), nil)
	tog2.AddCookie(cookie)
	trec2 := httptest.NewRecorder()
	s.Router().ServeHTTP(trec2, tog2)
	if trec2.Code != http.StatusOK {
		t.Fatalf("re-enable: %d %s", trec2.Code, trec2.Body.String())
	}
	got, _ = db.GetRule(d, landingRule.ID)
	if got.Disabled {
		t.Fatal("rule still disabled after second toggle")
	}
}
