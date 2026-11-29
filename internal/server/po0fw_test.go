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
		"panel_url":   "http://127.0.0.1:7788",
		"po0_fw_set":  true,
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
		"panel_url":   "http://127.0.0.1:7788",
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
