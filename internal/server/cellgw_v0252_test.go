package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// Tests for the v0.25.2 cellgw batch: Cloudflare domain sync (reusing
// the landing repo's CF token/client) and landing-repo exits.

type cfMock struct {
	zones      string // JSON array returned for GET /zones
	records    string // JSON array returned for GET dns_records
	failWith   string // if set, every call returns success:false with this message
	posts      []map[string]any
	puts       []map[string]any
	putPaths   []string
	recordsHit int
}

func (m *cfMock) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if m.failWith != "" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, `{"success":false,"errors":[{"code":10000,"message":%q}],"result":null}`, m.failWith)
			return
		}
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/zones"):
			fmt.Fprintf(w, `{"success":true,"errors":[],"result":%s}`, m.zones)
		case r.Method == "GET" && strings.Contains(r.URL.Path, "/dns_records"):
			m.recordsHit++
			fmt.Fprintf(w, `{"success":true,"errors":[],"result":%s}`, m.records)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/dns_records"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.posts = append(m.posts, body)
			fmt.Fprintf(w, `{"success":true,"errors":[],"result":{"id":"new1","type":"A","name":%q,"content":%q,"ttl":1,"proxied":false}}`, body["name"], body["content"])
		case r.Method == "PUT" && strings.Contains(r.URL.Path, "/dns_records/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.puts = append(m.puts, body)
			m.putPaths = append(m.putPaths, r.URL.Path)
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			fmt.Fprintf(w, `{"success":true,"errors":[],"result":{"id":%q,"type":"A","name":%q,"content":%q,"ttl":1,"proxied":false}}`, id, body["name"], body["content"])
		default:
			t.Errorf("unexpected CF call: %s %s", r.Method, r.URL.Path)
			_, _ = w.Write([]byte(`{"success":true,"errors":[],"result":[]}`))
		}
	})
}

func cfTestServer(t *testing.T, m *cfMock) (*Server, *http.Cookie, *sql.DB) {
	t.Helper()
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	srv := httptest.NewServer(m.handler(t))
	t.Cleanup(srv.Close)
	if err := db.SetSetting(d, "cf_api_token", "test-token-xxxx"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(d, "cf_api_base", srv.URL); err != nil {
		t.Fatal(err)
	}
	return s, admin, d
}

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

func mkCellgwNode(t *testing.T, d *sql.DB, name, relayHost string) *db.Node {
	t.Helper()
	n, err := db.CreateNode(d, name, "", "tok-"+name)
	if err != nil {
		t.Fatal(err)
	}
	if relayHost != "" {
		if _, err := d.Exec(`UPDATE nodes SET relay_host = ? WHERE id = ?`, relayHost, n.ID); err != nil {
			t.Fatal(err)
		}
		n.RelayHost = relayHost
	}
	return n
}

// --- CF zones / records -------------------------------------------------

func TestCellgwCFZonesNotConfigured(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "cf-none", "203.0.113.7")

	rec := doJSON(t, s, admin, "GET", fmt.Sprintf("/api/nodes/%d/cellgw/cf-zones", n.ID), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("zones: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Configured bool   `json:"configured"`
		Message    string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Configured {
		t.Fatal("configured must be false without a CF token")
	}
	if !strings.Contains(resp.Message, "落地仓库") {
		t.Fatalf("message should point at the landing-repo CF settings, got %q", resp.Message)
	}
}

func TestCellgwCFZonesAndRecords(t *testing.T) {
	m := &cfMock{
		zones:   `[{"id":"zone1","name":"example.com"},{"id":"zone2","name":"other.net"}]`,
		records: `[{"id":"r1","type":"A","name":"gw.example.com","content":"203.0.113.7","ttl":1,"proxied":false}]`,
	}
	s, admin, d := cfTestServer(t, m)
	n := mkCellgwNode(t, d, "cf-list", "203.0.113.7")

	rec := doJSON(t, s, admin, "GET", fmt.Sprintf("/api/nodes/%d/cellgw/cf-zones", n.ID), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("zones: %d %s", rec.Code, rec.Body.String())
	}
	var zr struct {
		Configured bool `json:"configured"`
		Zones      []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"zones"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &zr); err != nil {
		t.Fatal(err)
	}
	if !zr.Configured || len(zr.Zones) != 2 || zr.Zones[0].Name != "example.com" {
		t.Fatalf("zones resp = %+v", zr)
	}

	rec = doJSON(t, s, admin, "GET", fmt.Sprintf("/api/nodes/%d/cellgw/cf-records?zone_id=zone1", n.ID), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("records: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "gw.example.com") {
		t.Fatalf("records resp missing seeded record: %s", rec.Body.String())
	}
}

// --- CF sync ------------------------------------------------------------

func TestCellgwCFSyncCreatesRecordAndWritesBack(t *testing.T) {
	m := &cfMock{
		zones:   `[{"id":"zone1","name":"example.com"}]`,
		records: `[]`,
	}
	s, admin, d := cfTestServer(t, m)
	n := mkCellgwNode(t, d, "cf-sync", "203.0.113.7")

	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/cf-sync", n.ID),
		map[string]any{"zone_id": "zone1", "zone_name": "example.com", "prefix": "gw"})
	if rec.Code != http.StatusOK {
		t.Fatalf("sync: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Domain string `json:"domain"`
		IP     string `json:"ip"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Domain != "gw.example.com" || resp.IP != "203.0.113.7" {
		t.Fatalf("resp = %+v", resp)
	}
	if len(m.posts) != 1 || m.posts[0]["name"] != "gw.example.com" || m.posts[0]["content"] != "203.0.113.7" {
		t.Fatalf("CF posts = %+v", m.posts)
	}
	// Write-back: stored config carries the domain + sync state.
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil || raw == "" {
		t.Fatalf("stored config: raw=%q err=%v", raw, err)
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles[0]
	if p.Domain != "gw.example.com" || p.CFRecordIP != "203.0.113.7" || p.CFZoneID != "zone1" || p.CFRecordSyncedAt <= 0 {
		t.Fatalf("profile after sync = %+v", p)
	}
}

func TestCellgwCFSyncUpdatesExistingRecord(t *testing.T) {
	m := &cfMock{
		zones:   `[{"id":"zone1","name":"example.com"}]`,
		records: `[{"id":"r9","type":"A","name":"gw.example.com","content":"198.51.100.9","ttl":1,"proxied":false}]`,
	}
	s, admin, d := cfTestServer(t, m)
	n := mkCellgwNode(t, d, "cf-upd", "203.0.113.7")

	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/cf-sync", n.ID),
		map[string]any{"zone_id": "zone1", "zone_name": "example.com", "prefix": "gw"})
	if rec.Code != http.StatusOK {
		t.Fatalf("sync: %d %s", rec.Code, rec.Body.String())
	}
	if len(m.posts) != 0 {
		t.Fatalf("existing record must be updated, not created: posts=%+v", m.posts)
	}
	if len(m.puts) != 1 || !strings.HasSuffix(m.putPaths[0], "/dns_records/r9") || m.puts[0]["content"] != "203.0.113.7" {
		t.Fatalf("puts = %+v paths=%v", m.puts, m.putPaths)
	}
}

func TestCellgwCFSyncErrorSurfacedAndNothingWritten(t *testing.T) {
	m := &cfMock{failWith: "Authentication error"}
	s, admin, d := cfTestServer(t, m)
	n := mkCellgwNode(t, d, "cf-err", "203.0.113.7")

	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/cf-sync", n.ID),
		map[string]any{"zone_id": "zone1", "zone_name": "example.com", "prefix": "gw"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("sync with CF failure: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Authentication error") {
		t.Fatalf("real CF error must surface, got %s", rec.Body.String())
	}
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if raw != "" {
		t.Fatalf("failed sync must not write config, got %s", raw)
	}
}

func TestCellgwCFSyncRequiresIPv4(t *testing.T) {
	m := &cfMock{zones: `[{"id":"zone1","name":"example.com"}]`, records: `[]`}
	s, admin, d := cfTestServer(t, m)
	n := mkCellgwNode(t, d, "cf-noip", "") // no relay host, no gateway_ip

	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/cf-sync", n.ID),
		map[string]any{"zone_id": "zone1", "zone_name": "example.com", "prefix": "gw"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("sync without IPv4: %d %s", rec.Code, rec.Body.String())
	}
	if len(m.posts) != 0 || len(m.puts) != 0 {
		t.Fatal("no CF write may happen without a valid IPv4")
	}
}

// --- Landing-repo exits ---------------------------------------------------

const testSSLink = "ss://YWVzLTI1Ni1nY206cGFzc3dvcmQ@203.0.113.20:8388#old-name"

func mkRepoEntry(t *testing.T, d *sql.DB, name, protocol, uri string) db.NodeRepoEntry {
	t.Helper()
	e, err := db.CreateNodeRepoEntry(d, name, protocol, "203.0.113.20", 8388, uri, "", 0, "", db.NodeRepoCFFields{})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func saveCellgwWithProfile(t *testing.T, s *Server, admin *http.Cookie, nodeID int64, prof cellgw.ProfileConfig) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	return doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw", nodeID),
		map[string]any{"enabled": false, "config": json.RawMessage(raw)})
}

func repoBaseProfile() cellgw.ProfileConfig {
	prof := cellgw.DefaultProfile()
	prof.Domain = "gw.example.com"
	prof.GatewayIP = "203.0.113.7"
	prof.CertFile = "/tmp/cert.pem"
	prof.KeyFile = "/tmp/key.pem"
	return prof
}

func TestCellgwRepoExitResolvedAtSave(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "repo-ok", "203.0.113.7")
	entry := mkRepoEntry(t, d, "落地甲", "ss", testSSLink)

	prof := repoBaseProfile()
	prof.ExitKind = cellgw.ExitRepo
	prof.ExitRepoEntryID = entry.ID
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles[0]
	if p.ExitKind != cellgw.ExitSingBox {
		t.Fatalf("stored kind = %q, want singbox snapshot", p.ExitKind)
	}
	if !strings.Contains(p.ExitNodeLink, "203.0.113.20:8388") {
		t.Fatalf("snapshot link = %q", p.ExitNodeLink)
	}
	if p.ExitRepoEntryID != entry.ID || p.ExitRepoEntryName != "落地甲" {
		t.Fatalf("repo back-reference lost: %+v", p)
	}
	// The snapshot must actually convert to a sing-box outbound.
	if _, err := cellgw.SingBoxConfigJSON(p.ExitNodeLink, "127.0.0.1:1080"); err != nil {
		t.Fatalf("snapshot does not convert: %v", err)
	}
}

func TestCellgwRepoExitUnsupportedAndMissing(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "repo-bad", "203.0.113.7")
	// v0.25.2 item 4 made vmess a supported exit (sing-box full
	// protocol), so the "unsupported" fixture is snell — a protocol
	// sing-box genuinely has no outbound for.
	snell := mkRepoEntry(t, d, "snell 条目", "snell", "snell://psk@203.0.113.20:443")
	nolink := mkRepoEntry(t, d, "无链接条目", "ss", "")

	for name, tc := range map[string]struct {
		id      int64
		wantSub string
	}{
		"unsupported scheme": {snell.ID, "无法用作网关出口"},
		"no link":            {nolink.ID, "没有分享链接"},
		"missing entry":      {999999, "不存在"},
	} {
		prof := repoBaseProfile()
		prof.ExitKind = cellgw.ExitRepo
		prof.ExitRepoEntryID = tc.id
		rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: save = %d %s", name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), tc.wantSub) {
			t.Fatalf("%s: error %q missing %q", name, rec.Body.String(), tc.wantSub)
		}
	}
}

func TestCellgwRepoExitsListUsability(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "repo-list", "203.0.113.7")
	good := mkRepoEntry(t, d, "可用落地", "ss", testSSLink)
	bad := mkRepoEntry(t, d, "不可用落地", "vmess", "vmess://eyJ2IjoiMiJ9")

	rec := doJSON(t, s, admin, "GET", fmt.Sprintf("/api/nodes/%d/cellgw/repo-exits", n.ID), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("repo-exits: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Entries []cellgwRepoExitView `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byID := map[int64]cellgwRepoExitView{}
	for _, e := range resp.Entries {
		byID[e.ID] = e
	}
	if v := byID[good.ID]; !v.Usable || v.Name != "可用落地" || v.Host != "203.0.113.20" || v.Port != 8388 {
		t.Fatalf("good entry view = %+v", v)
	}
	if v := byID[bad.ID]; v.Usable || v.Reason == "" {
		t.Fatalf("bad entry must be unusable with a reason: %+v", v)
	}
}
