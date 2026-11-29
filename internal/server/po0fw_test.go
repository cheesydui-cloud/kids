package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nft/internal/db"
)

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
	stored, _ := db.GetSetting(d, po0FWSettingKey)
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
	kept, _ := db.GetSetting(d, po0FWSettingKey)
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
	cleared, _ := db.GetSetting(d, po0FWSettingKey)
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
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	moduleURL := issued.ModuleURL
	if !strings.Contains(moduleURL, ".srmodule") || !strings.HasPrefix(issued.ShadowrocketURL, "shadowrocket://install?module=") {
		t.Fatal("install links missing")
	}
	if !strings.Contains(issued.RouterCmd, ".host.sh") || strings.Contains(issued.RouterCmd, "logout") {
		t.Fatal("router command is not a single add script")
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
	if !strings.Contains(mod.Body.String(), "/po0fw/"+key+".js") {
		t.Fatal("module did not point at the panel script")
	}
	script := get("/po0fw/" + key + ".js")
	if script.Code != http.StatusOK {
		t.Fatalf("script status=%d", script.Code)
	}
	if !strings.Contains(script.Body.String(), "eastTokenValue") || strings.Contains(script.Body.String(), "homeTokenValue") {
		t.Fatal("phone script had the wrong credentials")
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
