package server

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nft/internal/cellgw"
	"nft/internal/cloudflare"
	"nft/internal/db"
)

// v0.25.5: save/enable validation split, ACME DNS-01 issuance against
// fake ACME + fake Cloudflare servers, renewal decisions, precheck.

// --- cert helpers ---------------------------------------------------------

func makeTestCertPEM(t *testing.T, domain string, days int) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Duration(days) * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func setAgentVersion(t *testing.T, d *sql.DB, nodeID int64, v string) {
	t.Helper()
	if _, err := d.Exec(`UPDATE nodes SET agent_version = ? WHERE id = ?`, v, nodeID); err != nil {
		t.Fatal(err)
	}
}

func saveCellgwEnabled(t *testing.T, s *Server, admin *http.Cookie, nodeID int64, prof cellgw.ProfileConfig, enabled bool) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	return doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw", nodeID),
		map[string]any{"enabled": enabled, "config": json.RawMessage(raw)})
}

// --- Save / enable split ----------------------------------------------------

func TestCellgwSaveWithoutCertNowAllowed(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "save-nocert", "203.0.113.7")

	prof := repoBaseProfile()
	prof.CertFile, prof.KeyFile = "", "" // the v0.25.4 wall: this used to 400
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("save without cert = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

func TestCellgwEnableWithoutCertBlockedItemized(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "enable-nocert", "203.0.113.7")
	setAgentVersion(t, d, n.ID, "v0.25.0")

	prof := repoBaseProfile()
	prof.CertFile, prof.KeyFile = "", ""
	prof.ClientCIDRs = []string{"203.0.113.0/24"}
	rec := saveCellgwEnabled(t, s, admin, n.ID, prof, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("enable without cert = %d %s, want 400", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "启用前检查未通过") || !strings.Contains(body, "证书或私钥文件路径没有填") {
		t.Fatalf("enable error should be itemized and name the cert: %s", body)
	}
	// And the config must NOT have been stored as enabled.
	en, _, err := db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if en {
		t.Fatal("failed enable must not persist enabled=1")
	}
}

func TestCellgwEnableACMEWithoutCertBlocked(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "enable-acme-nocert", "203.0.113.7")
	setAgentVersion(t, d, n.ID, "v0.25.0")

	prof := repoBaseProfile()
	prof.CertSource = cellgw.CertSourceACME
	prof.CertFile, prof.KeyFile = "", ""
	prof.ClientCIDRs = []string{"203.0.113.0/24"}
	rec := saveCellgwEnabled(t, s, admin, n.ID, prof, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("enable acme without cert = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "还没签发") {
		t.Fatalf("error should say the cert is not issued yet: %s", rec.Body.String())
	}
}

func TestCellgwEnableACMEWithStoredCertPasses(t *testing.T) {
	stubCellgwLookupAtNode(t, "203.0.113.7")
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "enable-acme-ok", "203.0.113.7")
	setAgentVersion(t, d, n.ID, "v0.25.0")

	certPEM, keyPEM := makeTestCertPEM(t, "gw.example.com", 90)
	if err := db.SetSetting(d, cellgwACMECertSetting(n.ID), certPEM); err != nil {
		t.Fatal(err)
	}
	// Production stores the key through SetSettingSecret (encrypted
	// since v0.25.16); this fixture originally used plain SetSetting,
	// which masked the v0.25.23 delivery bug. Keep it production-shaped.
	if err := db.SetSettingSecret(d, cellgwACMEKeySetting(n.ID), keyPEM); err != nil {
		t.Fatal(err)
	}
	prof := repoBaseProfile()
	prof.CertSource = cellgw.CertSourceACME
	prof.ACMEState = cellgw.ACMEStateReady
	prof.CertFile, prof.KeyFile = "", ""
	prof.ClientCIDRs = []string{"203.0.113.0/24"}
	rec := saveCellgwEnabled(t, s, admin, n.ID, prof, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable acme with stored cert = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// --- Renewal decisions --------------------------------------------------------

func TestACMEIssueDecisions(t *testing.T) {
	good, _ := makeTestCertPEM(t, "gw.example.com", 90)
	soon, _ := makeTestCertPEM(t, "gw.example.com", 10)
	wrong, _ := makeTestCertPEM(t, "other.example.com", 90)
	base := cellgw.ProfileConfig{CertSource: cellgw.CertSourceACME, Domain: "gw.example.com", ACMEState: cellgw.ACMEStateReady}
	cases := []struct {
		name string
		p    cellgw.ProfileConfig
		pem  string
		want bool
	}{
		{"no cert", base, "", true},
		{"healthy 90d", base, good, false},
		{"inside renewal window", base, soon, true},
		{"wrong domain", base, wrong, true},
		{"garbage pem", base, "junk", true},
	}
	for _, c := range cases {
		if got := acmeNeedsIssue(c.p, c.pem, time.Time{}); got != c.want {
			t.Errorf("%s: acmeNeedsIssue = %v, want %v", c.name, got, c.want)
		}
	}
	// A fresh failure suppresses automatic retry (backoff), even with
	// no cert at all; the card's manual retry bypasses this.
	failed := base
	failed.ACMEState = cellgw.ACMEStateFailed
	if acmeNeedsIssue(failed, "", time.Now()) {
		t.Error("recent failure should back off automatic issuance")
	}
	if !acmeNeedsIssue(failed, "", time.Now().Add(-time.Hour)) {
		t.Error("stale failure should allow issuance again")
	}
	// Manual source never needs ACME.
	manual := cellgw.ProfileConfig{CertSource: cellgw.CertSourceManual, Domain: "gw.example.com"}
	if acmeNeedsIssue(manual, "", time.Time{}) {
		t.Error("manual source must not trigger ACME")
	}
}

// --- Fake Cloudflare ----------------------------------------------------------

type fakeCF struct {
	mu    sync.Mutex
	zones []cloudflare.Zone
	recs  []cloudflare.DNSRecord
	seq   int
}

func (f *fakeCF) handler() http.HandlerFunc {
	write := func(w http.ResponseWriter, ok bool, result any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": ok, "errors": []any{}, "result": result})
	}
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/zones":
			name := r.URL.Query().Get("name")
			out := []cloudflare.Zone{}
			for _, z := range f.zones {
				if name == "" || strings.EqualFold(z.Name, name) {
					out = append(out, z)
				}
			}
			write(w, true, out)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/dns_records"):
			typ, name := r.URL.Query().Get("type"), r.URL.Query().Get("name")
			out := []cloudflare.DNSRecord{}
			for _, rec := range f.recs {
				if typ != "" && rec.Type != typ {
					continue
				}
				if name != "" && !strings.EqualFold(strings.TrimSuffix(rec.Name, "."), strings.TrimSuffix(name, ".")) {
					continue
				}
				out = append(out, rec)
			}
			write(w, true, out)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/dns_records"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.seq++
			rec := cloudflare.DNSRecord{
				ID: fmt.Sprintf("rec%d", f.seq), Type: body["type"].(string),
				Name: body["name"].(string), Content: body["content"].(string),
			}
			if ttl, ok := body["ttl"].(float64); ok {
				rec.TTL = int(ttl)
			}
			f.recs = append(f.recs, rec)
			write(w, true, rec)
		case r.Method == http.MethodPut && strings.Contains(path, "/dns_records/"):
			id := path[strings.LastIndex(path, "/")+1:]
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			for i := range f.recs {
				if f.recs[i].ID == id {
					f.recs[i].Content = body["content"].(string)
					write(w, true, f.recs[i])
					return
				}
			}
			write(w, false, nil)
		case r.Method == http.MethodDelete && strings.Contains(path, "/dns_records/"):
			id := path[strings.LastIndex(path, "/")+1:]
			kept := f.recs[:0]
			for _, rec := range f.recs {
				if rec.ID != id {
					kept = append(kept, rec)
				}
			}
			f.recs = kept
			write(w, true, cloudflare.DNSRecord{ID: id})
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusNotFound)
		}
	}
}

// --- Fake ACME (RFC 8555, JWS signatures not verified) ------------------------

type fakeACME struct {
	mu         sync.Mutex
	registered bool
	accepted   bool
	finalized  bool
	certPEM    []byte
	caCert     *x509.Certificate
	caKey      crypto.Signer
	base       string
	domain     string
}

func newFakeACME(t *testing.T) *fakeACME {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "Fake ACME CA"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		IsCA:         true,
		KeyUsage:     x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeACME{caCert: caCert, caKey: key}
}

func (f *fakeACME) jwsPayload(r *http.Request) map[string]any {
	var jws struct {
		Payload string `json:"payload"`
	}
	_ = json.NewDecoder(r.Body).Decode(&jws)
	if jws.Payload == "" {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(jws.Payload)
	if err != nil {
		return nil
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func (f *fakeACME) handler() http.HandlerFunc {
	nonce := func(w http.ResponseWriter) {
		w.Header().Set("Replay-Nonce", fmt.Sprintf("n-%d", time.Now().UnixNano()))
	}
	writeJSON := func(w http.ResponseWriter, code int, v any) {
		nonce(w)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := r.URL.Path
		switch {
		case path == "/directory":
			writeJSON(w, 200, map[string]any{
				"newNonce":   f.base + "/new-nonce",
				"newAccount": f.base + "/new-account",
				"newOrder":   f.base + "/new-order",
				"revokeCert": f.base + "/revoke-cert",
				"keyChange":  f.base + "/key-change",
			})
		case path == "/new-nonce":
			nonce(w)
			w.WriteHeader(http.StatusOK)
		case path == "/new-account":
			payload := f.jwsPayload(r)
			if payload != nil && payload["onlyReturnExisting"] == true {
				if !f.registered {
					nonce(w)
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"type":   "urn:ietf:params:acme:error:accountDoesNotExist",
						"detail": "no account yet",
						"status": 400,
					})
					return
				}
				w.Header().Set("Location", f.base+"/acct/1")
				writeJSON(w, 200, map[string]any{"status": "valid", "contact": []string{}, "orders": f.base + "/acct/1/orders"})
				return
			}
			f.registered = true
			w.Header().Set("Location", f.base+"/acct/1")
			writeJSON(w, 201, map[string]any{"status": "valid", "contact": []string{}, "orders": f.base + "/acct/1/orders"})
		case path == "/acct/1":
			writeJSON(w, 200, map[string]any{"status": "valid", "contact": []string{}})
		case path == "/new-order":
			payload := f.jwsPayload(r)
			if ids, ok := payload["identifiers"].([]any); ok && len(ids) > 0 {
				if id0, ok := ids[0].(map[string]any); ok {
					f.domain, _ = id0["value"].(string)
				}
			}
			w.Header().Set("Location", f.base+"/order/1")
			writeJSON(w, 201, f.orderJSON())
		case path == "/authz/1":
			status := "pending"
			if f.accepted {
				status = "valid"
			}
			writeJSON(w, 200, map[string]any{
				"status":     status,
				"expires":    time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"identifier": map[string]any{"type": "dns", "value": f.domain},
				"challenges": []any{map[string]any{
					"id": "1", "type": "dns-01", "status": status,
					"url": f.base + "/chal/1", "token": "test-token-123",
				}},
			})
		case path == "/chal/1":
			f.accepted = true
			writeJSON(w, 200, map[string]any{
				"id": "1", "type": "dns-01", "status": "processing",
				"url": f.base + "/chal/1", "token": "test-token-123",
			})
		case path == "/order/1":
			writeJSON(w, 200, f.orderJSON())
		case path == "/order/1/finalize":
			payload := f.jwsPayload(r)
			csrB64, _ := payload["csr"].(string)
			csrDER, err := base64.RawURLEncoding.DecodeString(csrB64)
			if err != nil {
				http.Error(w, "bad csr", 400)
				return
			}
			csr, err := x509.ParseCertificateRequest(csrDER)
			if err != nil {
				http.Error(w, "bad csr parse", 400)
				return
			}
			leaf := &x509.Certificate{
				SerialNumber: big.NewInt(time.Now().UnixNano()),
				Subject:      csr.Subject,
				DNSNames:     csr.DNSNames,
				NotBefore:    time.Now().Add(-time.Hour),
				NotAfter:     time.Now().Add(90 * 24 * time.Hour),
				KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
				ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			}
			leafDER, err := x509.CreateCertificate(rand.Reader, leaf, f.caCert, csr.PublicKey, f.caKey)
			if err != nil {
				http.Error(w, "sign: "+err.Error(), 500)
				return
			}
			var cb strings.Builder
			_ = pem.Encode(&cb, &pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
			caDER, _ := x509.CreateCertificate(rand.Reader, f.caCert, f.caCert, f.caCert.PublicKey, f.caKey)
			_ = pem.Encode(&cb, &pem.Block{Type: "CERTIFICATE", Bytes: caDER})
			f.certPEM = []byte(cb.String())
			f.finalized = true
			writeJSON(w, 200, f.orderJSON())
		case path == "/cert/1":
			nonce(w)
			w.Header().Set("Content-Type", "application/pem-certificate-chain")
			_, _ = w.Write(f.certPEM)
		default:
			http.Error(w, "unexpected "+path, http.StatusNotFound)
		}
	}
}

func (f *fakeACME) orderJSON() map[string]any {
	status := "pending"
	if f.finalized {
		status = "valid"
	} else if f.accepted {
		status = "ready"
	}
	o := map[string]any{
		"status":         status,
		"expires":        time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"identifiers":    []any{map[string]any{"type": "dns", "value": f.domain}},
		"authorizations": []any{f.base + "/authz/1"},
		"finalize":       f.base + "/order/1/finalize",
	}
	if f.finalized {
		o["certificate"] = f.base + "/cert/1"
	}
	return o
}

// --- Full issuance flow ---------------------------------------------------------

func TestACMEIssuanceEndToEnd(t *testing.T) {
	cf := &fakeCF{zones: []cloudflare.Zone{{ID: "z1", Name: "example.com"}}}
	cfSrv := httptest.NewServer(cf.handler())
	defer cfSrv.Close()
	acmeFake := newFakeACME(t)
	acmeSrv := httptest.NewServer(acmeFake.handler())
	defer acmeSrv.Close()
	acmeFake.base = acmeSrv.URL

	acctKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	iss := &acmeIssuer{
		cf:           &cloudflare.Client{Token: "tok", BaseURL: cfSrv.URL, HTTPClient: cfSrv.Client()},
		directory:    acmeSrv.URL + "/directory",
		accountKey:   acctKey,
		pollInterval: 10 * time.Millisecond,
		pollTimeout:  5 * time.Second,
		settle:       0,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	certPEM, keyPEM, err := iss.issue(ctx, "gw.example.com", "", "")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if !cellgw.CertCoversDomain(certPEM, "gw.example.com") {
		t.Fatal("issued cert does not cover gw.example.com")
	}
	st, err := cellgw.CertStatusFromPEM(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	if st.DaysLeft < 88 {
		t.Fatalf("issued cert days_left = %d, want ~90", st.DaysLeft)
	}
	// Key must pair with the cert.
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("issued pair does not load: %v", err)
	}
	// Challenge TXT must have been cleaned up afterwards.
	left, err := iss.cf.ListRecordsByName(ctx, "z1", "TXT", "_acme-challenge.gw.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("challenge TXT not cleaned up: %+v", left)
	}
}

// TestACMEIssueViaPanel wires the whole panel path: settings-driven
// CF + directory, save triggers issuance, state lands on the profile,
// the GET view reconciles, and enabling then passes.
func TestACMEIssueViaPanel(t *testing.T) {
	stubCellgwLookupAtNode(t, "203.0.113.7")
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "acme-panel", "203.0.113.7")
	setAgentVersion(t, d, n.ID, "v0.25.0")

	cf := &fakeCF{zones: []cloudflare.Zone{{ID: "z1", Name: "example.com"}}}
	cfSrv := httptest.NewServer(cf.handler())
	defer cfSrv.Close()
	acmeFake := newFakeACME(t)
	acmeSrv := httptest.NewServer(acmeFake.handler())
	defer acmeSrv.Close()
	acmeFake.base = acmeSrv.URL

	for k, v := range map[string]string{
		"cf_api_token":       "tok",
		"cf_api_base":        cfSrv.URL,
		settingACMEDirectory: acmeSrv.URL + "/directory",
	} {
		if err := db.SetSetting(d, k, v); err != nil {
			t.Fatal(err)
		}
	}

	prof := repoBaseProfile()
	prof.CertSource = cellgw.CertSourceACME
	prof.CertFile, prof.KeyFile = "", ""
	prof.ClientCIDRs = []string{"203.0.113.0/24"}
	// Saving (disabled) must succeed with no cert AND kick issuance.
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("save acme profile = %d %s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(60 * time.Second)
	var got cellgw.ProfileConfig
	for time.Now().Before(deadline) {
		p, ok := s.cellgwProfile(n.ID)
		if ok && p.ACMEState == cellgw.ACMEStateReady {
			got = p
			break
		}
		if ok && p.ACMEState == cellgw.ACMEStateFailed {
			t.Fatalf("issuance failed: %s", p.ACMEError)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got.ACMEState != cellgw.ACMEStateReady {
		p, _ := s.cellgwProfile(n.ID)
		t.Fatalf("acme state = %q (err %q), want ready", p.ACMEState, p.ACMEError)
	}
	certPEM, keyPEM := s.cellgwACMEStoredPair(n.ID)
	if certPEM == "" || keyPEM == "" {
		t.Fatal("issued pair not stored in settings")
	}
	st, err := cellgw.CertStatusFromPEM([]byte(certPEM))
	if err != nil {
		t.Fatal(err)
	}
	if got.ACMEFingerprint != st.Fingerprint {
		t.Fatalf("profile fingerprint %s != pair fingerprint %s", got.ACMEFingerprint, st.Fingerprint)
	}

	// GET view reconciles: acme_cert fingerprint == profile's.
	rec = doJSON(t, s, admin, "GET", fmt.Sprintf("/api/nodes/%d/cellgw", n.ID), nil)
	var view struct {
		ACMECert *cellgw.CertStatus `json:"acme_cert"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.ACMECert == nil || view.ACMECert.Fingerprint != st.Fingerprint {
		t.Fatalf("view acme_cert = %+v", view.ACMECert)
	}

	// Enabling now passes the cert gate.
	rec = saveCellgwEnabled(t, s, admin, n.ID, prof, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable after issuance = %d %s", rec.Code, rec.Body.String())
	}
}

// --- Precheck endpoint ------------------------------------------------------------

func TestCellgwPrecheckItems(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "precheck", "203.0.113.7")
	setAgentVersion(t, d, n.ID, "v0.25.0")

	old := cellgwLookupIP
	cellgwLookupIP = func(host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("203.0.113.7")}, nil
	}
	defer func() { cellgwLookupIP = old }()

	prof := repoBaseProfile() // manual cert paths filled, whitelist empty
	raw, _ := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/precheck", n.ID),
		map[string]any{"config": json.RawMessage(raw)})
	if rec.Code != http.StatusOK {
		t.Fatalf("precheck = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []precheckItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byKey := map[string]precheckItem{}
	for _, it := range resp.Items {
		byKey[it.Key] = it
	}
	if it := byKey["agent_version"]; it.OK == nil || !*it.OK {
		t.Errorf("agent_version = %+v, want ok", it)
	}
	if it := byKey["domain_a"]; it.OK == nil || !*it.OK {
		t.Errorf("domain_a = %+v, want ok (stubbed DNS points at the node)", it)
	}
	if it := byKey["whitelist"]; it.OK == nil || *it.OK || !strings.Contains(it.Detail, "观察模式") {
		t.Errorf("whitelist = %+v, want fail with observe-mode guidance", it)
	}
	if it := byKey["cert"]; it.OK != nil {
		t.Errorf("cert = %+v, want unknown (agent has not reported file state)", it)
	}

	// Observe mode flips the whitelist item to a pass with the
	// temporary-state warning.
	prof.ObserveOnly = true
	raw, _ = json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	rec = doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/precheck", n.ID),
		map[string]any{"config": json.RawMessage(raw)})
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	byKey = map[string]precheckItem{}
	for _, it := range resp.Items {
		byKey[it.Key] = it
	}
	if it := byKey["whitelist"]; it.OK == nil || !*it.OK {
		t.Errorf("whitelist (observe) = %+v, want ok", it)
	}
}

// TestCellgwPrecheckRepoResolution pins the v0.25.5 drill finding:
// the precheck must resolve a「落地仓库」selection exactly like save
// does before probing. A broken entry surfaces as the exit item's
// failure with the resolver's reason (previously the agent probed
// the unresolved form config and reported「出口链接还没填」even right
// after a successful save).
func TestCellgwPrecheckRepoResolution(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "precheck-repo", "203.0.113.7")
	setAgentVersion(t, d, n.ID, "v0.25.0")
	entry := mkRepoEntry(t, d, "落地甲", "ss", testSSLink)

	precheck := func(entryID int64) map[string]precheckItem {
		prof := repoBaseProfile()
		prof.ExitKind = cellgw.ExitRepo
		prof.ExitRepoEntryID = entryID
		prof.ExitNodeLink = ""
		raw, _ := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
		rec := doJSON(t, s, admin, "POST", fmt.Sprintf("/api/nodes/%d/cellgw/precheck", n.ID),
			map[string]any{"config": json.RawMessage(raw)})
		if rec.Code != http.StatusOK {
			t.Fatalf("precheck = %d %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Items []precheckItem `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		m := map[string]precheckItem{}
		for _, it := range resp.Items {
			m[it.Key] = it
		}
		return m
	}

	// Usable entry: the exit item must NOT carry the unresolved-form
	// complaint (no agent is connected here, so it stays "unknown").
	if it := precheck(entry.ID)["exit"]; strings.Contains(it.Detail, "出口链接还没填") || strings.Contains(it.Detail, "请先保存") {
		t.Errorf("exit (usable repo entry) = %+v, want no unresolved-form complaint", it)
	}
	// Missing entry: the resolver's reason becomes the exit verdict.
	if it := precheck(99999)["exit"]; it.OK == nil || *it.OK || !strings.Contains(it.Detail, "不存在") {
		t.Errorf("exit (missing repo entry) = %+v, want fail with resolver reason", it)
	}
}
