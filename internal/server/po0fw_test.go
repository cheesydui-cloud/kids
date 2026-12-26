package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"nft/internal/db"
)

func TestBuildPo0FWV2rayNCmd(t *testing.T) {
	got := buildPo0FWV2rayNCmd([]string{"pgnfw_phone", "pgnfw_home@0", "not-a-token"})
	want := "curl.exe -fsS --noproxy \"*\" --max-time 20 -X POST \"https://124.221.69.228/api/firewall/pgnfw_phone/add\"\n" +
		"curl.exe -fsS --noproxy \"*\" --max-time 20 -X POST \"https://124.221.69.228/api/firewall/pgnfw_home/add?slot=0\""
	if got != want {
		t.Fatalf("got %q", got)
	}
	if buildPo0FWV2rayNCmd(nil) != "" {
		t.Fatal("empty tokens produced a command")
	}
}

func TestNormalizePo0FWTokens(t *testing.T) {
	got, entries, err := normalizePo0FWTokens(`PO0FW_TOKENS="pgnfw_homeTokenValue@0,pgnfw_phoneTokenValue"`)
	if err != nil {
		t.Fatal(err)
	}
	if got != "pgnfw_homeTokenValue@0,pgnfw_phoneTokenValue" {
		t.Fatalf("stored=%q", got)
	}
	if len(entries) != 2 || entries[0].Slot == nil || *entries[0].Slot != 0 || entries[1].Slot != nil {
		t.Fatalf("entries=%+v", entries)
	}
	if strings.Contains(entries[0].Prefix, "homeTokenValue") {
		t.Fatalf("prefix leaked token: %q", entries[0].Prefix)
	}

	if _, _, err := normalizePo0FWTokens("not-a-token"); err == nil {
		t.Fatal("expected reject")
	}
	if _, _, err := normalizePo0FWTokens("pgnfw_abc@"); err == nil {
		t.Fatal("expected bare @ reject")
	}
	stored, _, err := normalizePo0FWTokens("pgnfw_abc@00")
	if err != nil || stored != "pgnfw_abc@0" {
		t.Fatalf("stored=%q err=%v", stored, err)
	}
}

func TestMergePo0FWKeepsNamedCredential(t *testing.T) {
	existing := []po0FWStoredItem{{Name: "广州入口", Token: "pgnfw_homeTokenValue@0"}}
	stored, entries, err := mergePo0FW(existing, []po0FWItem{
		{Name: "广州入口", KeepName: "广州入口"},
		{Name: "华东", Token: "pgnfw_eastTokenValue"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "pgnfw_homeTokenValue") == false || !strings.Contains(stored, "华东") {
		t.Fatalf("stored=%s", stored)
	}
	if len(entries) != 2 || entries[0].Name != "广州入口" || entries[1].Name != "华东" {
		t.Fatalf("entries=%+v", entries)
	}
	if _, _, err := mergePo0FW(existing, []po0FWItem{{Name: "华东", Token: ""}}); err == nil {
		t.Fatal("new machine without a token should fail")
	}
}

func TestPo0FWSettingsHideToken(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	body, _ := json.Marshal(map[string]any{
		"panel_url":  "http://127.0.0.1:7788",
		"po0_fw_set": true,
		"po0_fw_items": []map[string]string{
			{"name": "广州入口", "token": `curl -X POST https://124.221.69.228/api/firewall/pgnfw_homeTokenValue@0/add`},
			{"name": "华东", "token": "pgnfw_eastTokenValue"},
		},
	})
	req := newTestRequest("POST", "/api/settings", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "homeTokenValue") || strings.Contains(rec.Body.String(), "eastTokenValue") {
		t.Fatal("save response echoed a credential")
	}
	stored, _ := db.GetSettingSecret(d, po0FWSettingKey)
	if !strings.Contains(stored, "pgnfw_homeTokenValue@0") || !strings.Contains(stored, "广州入口") {
		t.Fatalf("stored=%q", stored)
	}

	req = newTestRequest("GET", "/api/settings", nil)
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "homeTokenValue") || strings.Contains(rec.Body.String(), "pgnfw_") {
		t.Fatal("settings response echoed the credential")
	}
	var settings map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	rawEntries, _ := json.Marshal(settings["po0_fw_entries"])
	if !strings.Contains(string(rawEntries), "广州入口") || !strings.Contains(string(rawEntries), "华东") {
		t.Fatalf("entries=%s", rawEntries)
	}

	var auditPayload string
	if err := d.QueryRow(`SELECT payload FROM audit_logs WHERE action='settings.po0_fw' ORDER BY id DESC LIMIT 1`).Scan(&auditPayload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(auditPayload, "pgnfw_") || strings.Contains(auditPayload, "homeTokenValue") {
		t.Fatalf("audit payload leaked credential: %q", auditPayload)
	}

	body, _ = json.Marshal(map[string]any{"panel_url": "http://127.0.0.1:7788"})
	req = newTestRequest("POST", "/api/settings", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unrelated save: %d %s", rec.Code, rec.Body.String())
	}
	kept, _ := db.GetSettingSecret(d, po0FWSettingKey)
	if kept != stored {
		t.Fatalf("unrelated save changed credentials: %q", kept)
	}

	body, _ = json.Marshal(map[string]any{
		"panel_url":    "http://127.0.0.1:7788",
		"po0_clear_fw": true,
	})
	req = newTestRequest("POST", "/api/settings", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body.String())
	}
	cleared, _ := db.GetSettingSecret(d, po0FWSettingKey)
	if cleared != "" {
		t.Fatalf("clear left %q", cleared)
	}
}

func TestPo0FWModuleInstallsPhoneAndRouterSeparately(t *testing.T) {
	if requestLogPath("/po0fw/secret.srmodule") != "/po0fw/…" || requestLogPath("/healthz") != "/healthz" {
		t.Fatal("request log path did not hide the module key")
	}
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	body, _ := json.Marshal(map[string]any{
		"panel_url":  "http://127.0.0.1:7788",
		"po0_fw_set": true,
		"po0_fw_items": []map[string]string{
			{"name": "广州入口", "token": "pgnfw_homeTokenValue@0"},
			{"name": "华东", "token": "pgnfw_eastTokenValue"},
		},
	})
	req := newTestRequest("POST", "/api/settings", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}

	req = newTestRequest("GET", "/api/settings", nil)
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	var settings map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	rawEntries, _ := json.Marshal(settings["po0_fw_entries"])
	if strings.Contains(string(rawEntries), "pgnfw_") {
		t.Fatal("settings leaked a credential")
	}
	var entries []po0FWEntry
	if err := json.Unmarshal(rawEntries, &entries); err != nil {
		t.Fatal(err)
	}
	byName := map[string]po0FWEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	if byName["广州入口"].InModule || !byName["华东"].InModule {
		t.Fatalf("phone flags: home=%v east=%v", byName["广州入口"].InModule, byName["华东"].InModule)
	}

	req = newTestRequest("POST", "/api/settings/po0-module", strings.NewReader(`{"rotate":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("issue: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "pgnfw_") || strings.Contains(rec.Body.String(), "homeTokenValue") || strings.Contains(rec.Body.String(), "eastTokenValue") {
		t.Fatal("issue response leaked a credential")
	}
	var issued struct {
		ModuleURL       string `json:"module_url"`
		ShadowrocketURL string `json:"shadowrocket_url"`
		RouterCmd       string `json:"router_cmd"`
		OpenWrtCmd      string `json:"openwrt_cmd"`
		ClashRule       string `json:"clash_rule"`
		ClashTokens     string `json:"clash_tokens"`
		V2rayNCmd       string `json:"v2rayn_cmd"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	moduleURL := issued.ModuleURL
	if !strings.Contains(moduleURL, ".srmodule?v="+po0FWScriptRev) || !strings.HasPrefix(issued.ShadowrocketURL, "shadowrocket://install?module=") || !strings.Contains(issued.ShadowrocketURL, "v%3D"+po0FWScriptRev) {
		t.Fatal("install links missing")
	}
	if !strings.Contains(issued.RouterCmd, ".host.sh") || strings.Contains(issued.RouterCmd, "logout") {
		t.Fatal("router command is not a single add script")
	}
	if !strings.Contains(issued.OpenWrtCmd, ".openwrt.sh") || strings.Contains(issued.OpenWrtCmd, "logout") || issued.ClashTokens != "" || issued.V2rayNCmd != "" {
		t.Fatal("openwrt command missing, or a credential command was returned without a copy request")
	}
	if issued.ClashRule != "IP-CIDR,124.221.69.228/32,DIRECT,no-resolve" {
		t.Fatal("clash rule missing")
	}
	key := moduleURL[strings.LastIndex(moduleURL, "/")+1 : strings.LastIndex(moduleURL, ".srmodule")]
	if !validPo0FWModuleKey(key) {
		t.Fatal("module key was not issued")
	}

	req = newTestRequest("GET", "/api/settings", nil)
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), key) {
		t.Fatal("settings echoed the module key")
	}
	var auditTarget, auditPayload string
	if err := d.QueryRow(`SELECT target, payload FROM audit_logs WHERE action='settings.po0_fw_module' ORDER BY id DESC LIMIT 1`).Scan(&auditTarget, &auditPayload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(auditTarget+auditPayload, key) || strings.Contains(auditTarget+auditPayload, "pgnfw_") {
		t.Fatal("audit stored the module key or credential")
	}

	get := func(path string) *httptest.ResponseRecorder {
		req := newTestRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec
	}
	mod := get("/po0fw/" + key + ".srmodule")
	if mod.Code != http.StatusOK || !strings.Contains(mod.Body.String(), "IP-CIDR,124.221.69.228/32,DIRECT,no-resolve") {
		t.Fatalf("module status=%d", mod.Code)
	}
	if strings.Contains(mod.Body.String(), "pgnfw_") || strings.Contains(mod.Body.String(), "eastTokenValue") {
		t.Fatal("module file contained a credential")
	}
	if !strings.Contains(mod.Body.String(), "/po0fw/"+key+".js?v=3") || !strings.Contains(mod.Body.String(), "script-update-interval=600") {
		t.Fatal("module did not point at a cache-busted panel script")
	}
	if !strings.Contains(mod.Body.String(), "bypass-tun = ") || !strings.Contains(mod.Body.String(), "tun-excluded-routes = ") || !strings.Contains(mod.Body.String(), "124.221.69.228/32") || !strings.Contains(mod.Body.String(), "skip-proxy = ") || !strings.Contains(mod.Body.String(), "192.168.0.0/16") {
		t.Fatal("module did not exclude the firewall address from the tunnel")
	}
	script := get("/po0fw/" + key + ".js")
	if script.Code != http.StatusOK {
		t.Fatalf("script status=%d", script.Code)
	}
	if !strings.Contains(script.Body.String(), "eastTokenValue") || strings.Contains(script.Body.String(), "homeTokenValue") {
		t.Fatal("phone script had the wrong credentials")
	}
	if !strings.Contains(script.Body.String(), `opts.policy = "DIRECT"`) || !strings.Contains(script.Body.String(), `policy-descriptor`) || !strings.Contains(script.Body.String(), `insecure: true`) || !strings.Contains(script.Body.String(), `SCRIPT_REV = "`+po0FWScriptRev+`"`) {
		t.Fatal("phone script did not try direct policies")
	}
	host := get("/po0fw/" + key + ".host.sh")
	if host.Code != http.StatusOK {
		t.Fatalf("host status=%d", host.Code)
	}
	hostBody := host.Body.String()
	if !strings.Contains(hostBody, "homeTokenValue") || strings.Contains(hostBody, "eastTokenValue") || !strings.Contains(hostBody, "--noproxy") {
		t.Fatal("router script had the wrong credentials")
	}
	if strings.Contains(hostBody, "\nexit") || strings.Contains(hostBody, "logout") {
		t.Fatal("router script would end the SSH session")
	}
	run := get("/po0fw/" + key + ".run.sh")
	if run.Code != http.StatusOK {
		t.Fatalf("run status=%d", run.Code)
	}
	runBody := run.Body.String()
	if !strings.Contains(runBody, "homeTokenValue") || !strings.Contains(runBody, "eastTokenValue") || !strings.Contains(runBody, "--noproxy") {
		t.Fatal("openwrt runner did not include every saved machine")
	}
	if strings.Contains(runBody, "\nexit") || strings.Contains(runBody, "logout") {
		t.Fatal("openwrt runner would end the SSH session")
	}
	ow := get("/po0fw/" + key + ".openwrt.sh")
	if ow.Code != http.StatusOK {
		t.Fatalf("openwrt status=%d", ow.Code)
	}
	owBody := ow.Body.String()
	if strings.Contains(owBody, "pgnfw_") || strings.Contains(owBody, "homeTokenValue") || strings.Contains(owBody, "logout") || strings.Contains(owBody, "\nexit") {
		t.Fatal("openwrt installer leaked a credential or would end the SSH session")
	}
	if !strings.Contains(owBody, "/po0fw/"+key+".run.sh") || !strings.Contains(owBody, "/usr/bin/po0fw") || !strings.Contains(owBody, "99-po0fw") {
		t.Fatal("openwrt installer did not install the scheduled job")
	}
	copyReq := newTestRequest("POST", "/api/settings/po0-module", strings.NewReader(`{"rotate":false,"clash_copy":true}`))
	copyReq.Header.Set("Content-Type", "application/json")
	copyReq.AddCookie(admin)
	copyRec := httptest.NewRecorder()
	s.Router().ServeHTTP(copyRec, copyReq)
	if copyRec.Code != http.StatusOK || !strings.Contains(copyRec.Body.String(), "eastTokenValue") || strings.Contains(copyRec.Body.String(), "homeTokenValue") {
		t.Fatalf("clash copy status=%d body leaked home or missed phone token", copyRec.Code)
	}
	v2Req := newTestRequest("POST", "/api/settings/po0-module", strings.NewReader(`{"rotate":false,"v2rayn_copy":true}`))
	v2Req.Header.Set("Content-Type", "application/json")
	v2Req.AddCookie(admin)
	v2Rec := httptest.NewRecorder()
	s.Router().ServeHTTP(v2Rec, v2Req)
	if v2Rec.Code != http.StatusOK {
		t.Fatalf("v2rayn copy status=%d %s", v2Rec.Code, v2Rec.Body.String())
	}
	var v2Issued struct {
		V2rayNCmd string `json:"v2rayn_cmd"`
	}
	if err := json.Unmarshal(v2Rec.Body.Bytes(), &v2Issued); err != nil {
		t.Fatal(err)
	}
	if v2Issued.V2rayNCmd != `curl.exe -fsS --noproxy "*" --max-time 20 -X POST "https://124.221.69.228/api/firewall/pgnfw_eastTokenValue/add"` || strings.Contains(v2Issued.V2rayNCmd, "homeTokenValue") {
		t.Fatalf("v2rayn cmd=%q", v2Issued.V2rayNCmd)
	}
	if got := get("/po0fw/" + strings.Repeat("ab", 32) + ".js"); got.Code != http.StatusNotFound {
		t.Fatalf("wrong key status=%d", got.Code)
	}

	req = newTestRequest("POST", "/api/settings/po0-module", strings.NewReader(`{"rotate":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body.String())
	}
	if get("/po0fw/"+key+".js").Code != http.StatusNotFound {
		t.Fatal("old module link still worked after rotate")
	}
}

func TestParsePo0FWStatusKeepsEachLimit(t *testing.T) {
	enabled, limit, entries, err := parsePo0FWStatus([]byte(`{"enabled":true,"whitelist":[{"ip":"1.2.3.0/24","slot":1}]}`))
	if err != nil || !enabled || limit != nil || len(entries) != 1 || entries[0].Slot == nil || *entries[0].Slot != 1 {
		t.Fatalf("missing limit: enabled=%v limit=%v entries=%+v err=%v", enabled, limit, entries, err)
	}
	for _, n := range []int{5, 6, 7, 8} {
		_, limit, _, err = parsePo0FWStatus([]byte(`{"enabled":true,"limit":` + strconv.Itoa(n) + `,"whitelist":[]}`))
		if err != nil || limit == nil || *limit != n {
			t.Fatalf("limit %d parsed as %v err=%v", n, limit, err)
		}
	}
	_, limit, entries, err = parsePo0FWStatus([]byte(`{"enabled":false,"limit":null,"currentIp":"203.0.113.8","whitelist":[{"ip":"9.9.9.0/24","slot":null}]}`))
	if err != nil || limit != nil || len(entries) != 1 || entries[0].Slot != nil {
		t.Fatalf("null limit: limit=%v entries=%+v err=%v", limit, entries, err)
	}
}

func TestPo0FWStatusURLIsReadOnly(t *testing.T) {
	got, err := po0FWStatusRequestURL("https://124.221.69.228/", "pgnfw_homeTokenValue@3")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://124.221.69.228/api/firewall/pgnfw_homeTokenValue" || strings.Contains(got, "/add") || strings.Contains(got, "slot=") {
		t.Fatalf("url=%s", got)
	}
}

func TestPo0FWWhitelistReadsLimitPerMachine(t *testing.T) {
	var mu sync.Mutex
	var hits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || strings.Contains(r.URL.Path, "/add") || r.URL.RawQuery != "" || strings.Contains(r.URL.Path, "@") {
			t.Errorf("upstream %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}
		mu.Lock()
		hits++
		mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "pgnfw_homeTokenValue"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"enabled": true,
				"limit": 8,
				"currentIp": "203.0.113.50",
				"whitelist": [
					{"ip": "1.2.3.0/24", "slot": null},
					{"ip": "5.6.7.0/24", "slot": 2},
					{"ip": "8.8.8.0/24", "slot": 0},
					{"ip": "7.7.7.0/24"},
					{"ip": "6.6.6.0/24", "slot": 1},
					"ignore-me",
					{"ip": "4.4.4.0/24", "slot": 3},
					{"ip": "3.3.3.0/24", "slot": null}
				]
			}`))
		case strings.Contains(r.URL.Path, "pgnfw_eastTokenValue"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("pgnfw_eastTokenValue"))
		case strings.Contains(r.URL.Path, "pgnfw_southTokenValue"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"enabled":true,"whitelist":[{"ip":"2.2.2.0/24","slot":null}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	prev := po0FWStatusBase
	po0FWStatusBase = upstream.URL
	t.Cleanup(func() { po0FWStatusBase = prev })
	prevPlace := po0FWPlaceLookup
	po0FWPlaceLookup = func(ip string) string {
		if ip == "8.8.8.0/24" {
			return "测试地点"
		}
		return ""
	}
	t.Cleanup(func() { po0FWPlaceLookup = prevPlace })

	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	_, userCookie := loginAsUser(t, d, 1)

	req := newTestRequest("GET", "/api/settings/po0-whitelist", nil)
	req.AddCookie(userCookie)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "pgnfw_") {
		t.Fatalf("user: %d %s", rec.Code, rec.Body.String())
	}

	req = newTestRequest("GET", "/api/settings/po0-whitelist", nil)
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "pgnfw_") {
		t.Fatalf("empty: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if hits != 0 {
		t.Fatalf("empty settings called upstream %d times", hits)
	}
	mu.Unlock()

	body, _ := json.Marshal(map[string]any{
		"panel_url":  "http://127.0.0.1:7788",
		"po0_fw_set": true,
		"po0_fw_items": []map[string]string{
			{"name": "广州入口", "token": "pgnfw_homeTokenValue@0"},
			{"name": "华东", "token": "pgnfw_eastTokenValue"},
			{"name": "华南", "token": "pgnfw_southTokenValue"},
		},
	})
	req = newTestRequest("POST", "/api/settings", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}

	req = newTestRequest("GET", "/api/settings/po0-whitelist", nil)
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("whitelist: %d %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, leak := range []string{"pgnfw_", "homeTokenValue", "eastTokenValue", "southTokenValue", "203.0.113.50", "/add"} {
		if strings.Contains(raw, leak) {
			t.Fatalf("response leaked %q", leak)
		}
	}
	var resp struct {
		Machines []struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
			Limit   *int   `json:"limit"`
			Count   int    `json:"count"`
			Entries []struct {
				IP    string `json:"ip"`
				Slot  *int   `json:"slot"`
				Place string `json:"place"`
			} `json:"entries"`
			Error string `json:"error"`
		} `json:"machines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Machines) != 3 {
		t.Fatalf("machines=%d", len(resp.Machines))
	}
	byName := map[string]int{}
	for i, m := range resp.Machines {
		byName[m.Name] = i
	}
	home := resp.Machines[byName["广州入口"]]
	if !home.Enabled || home.Limit == nil || *home.Limit != 8 || home.Count != 7 || home.Error != "" {
		t.Fatalf("home=%+v", home)
	}
	want := []struct {
		ip   string
		slot *int
	}{
		{"8.8.8.0/24", intPtr(0)},
		{"6.6.6.0/24", intPtr(1)},
		{"5.6.7.0/24", intPtr(2)},
		{"4.4.4.0/24", intPtr(3)},
		{"1.2.3.0/24", nil},
		{"7.7.7.0/24", nil},
		{"3.3.3.0/24", nil},
	}
	if len(home.Entries) != len(want) {
		t.Fatalf("entries=%+v", home.Entries)
	}
	for i, w := range want {
		got := home.Entries[i]
		if got.IP != w.ip || (w.slot == nil) != (got.Slot == nil) || (w.slot != nil && *got.Slot != *w.slot) {
			t.Fatalf("entry %d got %+v", i, got)
		}
		wantPlace := ""
		if w.ip == "8.8.8.0/24" {
			wantPlace = "测试地点"
		}
		if got.Place != wantPlace {
			t.Fatalf("entry %d place %q", i, got.Place)
		}
	}
	east := resp.Machines[byName["华东"]]
	if east.Error != "读取失败（HTTP 500）" || east.Limit != nil || east.Count != 0 {
		t.Fatalf("east=%+v", east)
	}
	south := resp.Machines[byName["华南"]]
	if south.Error != "" || south.Limit != nil || south.Count != 1 || len(south.Entries) != 1 || south.Entries[0].IP != "2.2.2.0/24" {
		t.Fatalf("south=%+v", south)
	}

	auditRows, err := d.Query(`SELECT payload FROM audit_logs`)
	if err != nil {
		t.Fatal(err)
	}
	defer auditRows.Close()
	for auditRows.Next() {
		var payload string
		if err := auditRows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(payload, "pgnfw_") || strings.Contains(payload, "TokenValue") {
			t.Fatalf("audit leaked credential: %s", payload)
		}
	}
}

func intPtr(n int) *int { return &n }

func TestPo0FWPlaceLabel(t *testing.T) {
	cases := []struct {
		region string
		want   string
	}{
		{"中国|福建省|福州市|中国电信|CN", "福建 福州"},
		{"中国|北京市|北京市|联通|CN", "北京"},
		{"中国|广东省|深圳市|电信|CN", "广东 深圳"},
		{"中国|0|0|中国电信|CN", ""},
		{"Australia|Queensland|0|0|AU", "Australia Queensland"},
		{"Reserved|Reserved|Reserved|0|0", ""},
	}
	for _, c := range cases {
		if got := po0FWPlaceLabel(c.region); got != c.want {
			t.Fatalf("%q: got %q want %q", c.region, got, c.want)
		}
	}
	if po0FWPlaceQueryIP("222.140.170.0/24") != "222.140.170.1" {
		t.Fatal("query address")
	}
	if po0FWPlaceQueryIP("10.1.2.3") != "10.1.2.3" || po0FWPlaceQueryIP("not-an-ip") != "" {
		t.Fatal("query parse")
	}
}

func TestPo0FWPlaceLookup(t *testing.T) {
	if got := lookupPo0FWPlace("10.1.2.0/24"); got != "" {
		t.Fatalf("private place %q", got)
	}
	if got := lookupPo0FWPlace("not-an-ip"); got != "" {
		t.Fatalf("bad place %q", got)
	}
	got := lookupPo0FWPlace("1.0.8.0/24")
	if got != "广东 广州" {
		t.Fatalf("guangzhou place %q", got)
	}
	nanjing := lookupPo0FWPlace("114.114.114.114")
	if !strings.Contains(nanjing, "南京") {
		t.Fatalf("nanjing place %q", nanjing)
	}
}
