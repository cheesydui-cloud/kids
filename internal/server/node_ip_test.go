package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nft/internal/db"
)

func TestEffectiveEgressPrecedence(t *testing.T) {
	n := &db.Node{}
	if ip, src := effectiveEgress(n, ""); ip != "" || src != "" {
		t.Errorf("empty node: got %q/%q, want empty", ip, src)
	}
	if ip, src := effectiveEgress(n, "114.111.176.37"); ip != "114.111.176.37" || src != "entry" {
		t.Errorf("entry fallback: got %q/%q", ip, src)
	}
	n.EgressIPProbed = "133.18.42.107"
	if ip, src := effectiveEgress(n, "114.111.176.37"); ip != "133.18.42.107" || src != "probed" {
		t.Errorf("probed beats entry: got %q/%q", ip, src)
	}
	n.EgressIP = "8.8.8.8"
	if ip, src := effectiveEgress(n, "114.111.176.37"); ip != "8.8.8.8" || src != "manual" {
		t.Errorf("manual beats probed: got %q/%q", ip, src)
	}
	if ip, src := effectiveEgress(nil, "1.2.3.4"); ip != "" || src != "" {
		t.Errorf("nil node: got %q/%q, want empty", ip, src)
	}
}

func TestNodeIPInfoDualIP(t *testing.T) {
	s := &Server{}
	// nb.ix shape: entry domain backed by a CN A record, probed egress in JP.
	n := &db.Node{
		RelayHost:        "shaix.example.com",
		BackendIP:        "114.111.176.37",
		EgressIPProbed:   "133.18.42.107",
		EgressIPProbedAt: 1700000000,
	}
	info := s.nodeIPInfo(n)
	if info.EntryIP != "114.111.176.37" || info.EntryCountry != "CN" {
		t.Errorf("entry = %q/%q, want 114.111.176.37/CN", info.EntryIP, info.EntryCountry)
	}
	if info.EgressIP != "133.18.42.107" || info.EgressSource != "probed" || info.EgressCountry != "JP" {
		t.Errorf("egress = %q/%q/%q, want 133.18.42.107/probed/JP", info.EgressIP, info.EgressSource, info.EgressCountry)
	}
	if info.WhitelistIP != "133.18.42.107" {
		t.Errorf("whitelist ip = %q, want the egress 133.18.42.107", info.WhitelistIP)
	}
	if !info.DualIP {
		t.Errorf("dual_ip = false, want true (entry CN != egress JP)")
	}
	// Manual override takes over egress, whitelist and country.
	n.EgressIP = "8.8.8.8"
	info = s.nodeIPInfo(n)
	if info.EgressIP != "8.8.8.8" || info.EgressSource != "manual" || info.EgressCountry != "US" || info.WhitelistIP != "8.8.8.8" {
		t.Errorf("manual egress = %q/%q/%q wl=%q, want 8.8.8.8/manual/US", info.EgressIP, info.EgressSource, info.EgressCountry, info.WhitelistIP)
	}
}

func TestNodeIPInfoSingleIP(t *testing.T) {
	s := &Server{}
	n := &db.Node{RelayHost: "101.226.65.1"}
	info := s.nodeIPInfo(n)
	if info.EntryIP != "101.226.65.1" || info.EgressIP != "101.226.65.1" || info.EgressSource != "entry" {
		t.Errorf("single-ip = entry %q egress %q/%q, want all 101.226.65.1/entry", info.EntryIP, info.EgressIP, info.EgressSource)
	}
	if info.DualIP {
		t.Errorf("dual_ip = true for a single-IP node, want false")
	}
	if info.EntryCountry != "CN" || info.EgressCountry != "CN" {
		t.Errorf("countries = %q/%q, want CN/CN", info.EntryCountry, info.EgressCountry)
	}
}

func TestSetNodeEgressIPAPI(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	node, err := db.CreateNode(d, "ix-api", "https://panel", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetNodeEgressProbed(d, node.ID, "133.18.42.107", 1700000000); err != nil {
		t.Fatal(err)
	}
	post := func(payload any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		req := newTestRequest("POST", fmt.Sprintf("/api/nodes/%d/egress-ip", node.ID), bytes.NewReader(body))
		req.AddCookie(admin)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec
	}
	// Invalid value rejected.
	if rec := post(map[string]string{"egress_ip": "not-an-ip"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid egress status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	// Save an override: response carries it as the effective egress and the
	// whitelist address, and the audit log records the whitelist semantics.
	rec := post(map[string]string{"egress_ip": "8.8.8.8"})
	if rec.Code != http.StatusOK {
		t.Fatalf("save egress status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		IPInfo nodeIPInfo `json:"ip_info"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.IPInfo.EgressIP != "8.8.8.8" || resp.IPInfo.EgressSource != "manual" || resp.IPInfo.WhitelistIP != "8.8.8.8" {
		t.Fatalf("ip_info after save = %+v", resp.IPInfo)
	}
	logs, _, err := db.ListAuditLogs(d, db.AuditFilter{Query: "node.egress_ip"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range logs {
		if strings.Contains(l.Payload, "8.8.8.8") && strings.Contains(l.Payload, "加白") {
			found = true
		}
	}
	if !found {
		t.Fatalf("audit log lacks the egress save with whitelist note: %+v", logs)
	}
	// Clearing returns the node to its probed egress.
	rec = post(map[string]string{"egress_ip": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear egress status = %d body=%s", rec.Code, rec.Body.String())
	}
	resp.IPInfo = nodeIPInfo{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.IPInfo.EgressIP != "133.18.42.107" || resp.IPInfo.EgressSource != "probed" {
		t.Fatalf("ip_info after clear = %+v, want probed egress", resp.IPInfo)
	}
	// The detail endpoint serves the same ip_info block.
	req := newTestRequest("GET", fmt.Sprintf("/api/nodes/%d", node.ID), nil)
	req.AddCookie(admin)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get node status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"ip_info"`) || !strings.Contains(rec.Body.String(), `"whitelist_ip":"133.18.42.107"`) {
		t.Fatalf("detail response missing ip_info/whitelist_ip: %s", rec.Body.String()[:400])
	}
}
