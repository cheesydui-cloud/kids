package server

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	"nft/internal/cellgw"
	"nft/internal/cloudflare"
	"nft/internal/db"
)

// --- Cellgw ACME DNS-01 issuance (v0.25.5) -------------------------------
//
// Design v3 §5 always said the gateway certificate should come from
// DNS-01 automation; v0.25.0 shipped only a stub, which left the user
// walled at "证书或私钥文件路径没有填" — the cert could not exist yet
// because nothing could create it. This file is the real issuer.
//
// Library choice: golang.org/x/crypto/acme. It is already a module
// dependency (no new supply chain), implements RFC 8555 including
// orders + DNS-01, and the flow here is a single domain per node —
// lego would add a large dependency tree for providers we never use,
// since DNS is always Cloudflare via the panel's existing client.
//
// Trust boundaries: the Cloudflare token is the one the landing repo
// already uses (settings cf_api_token / cf_api_base). The ACME
// account key is panel-wide and lives in settings. Issued pairs are
// stored in dedicated settings keys (never in the config document,
// which the API echoes to the browser) and travel to the agent only
// inside the authenticated cellgw_config frame.

const (
	acmeDefaultDirectory = "https://acme-v02.api.letsencrypt.org/directory"

	settingACMEDirectory  = "cellgw_acme_directory" // override (tests / staging CA)
	settingACMEAccountKey = "cellgw_acme_account_key"
	settingACMEAccountURI = "cellgw_acme_account_uri"

	// Renewal window: re-issue when the stored cert has less than
	// this left (Let's Encrypt certs live 90 days).
	acmeRenewBeforeDays = 30
	// Failed issuances are not retried automatically more often than
	// this (LE rate limits are real; the operator can always force a
	// retry from the card).
	acmeFailureBackoff = 30 * time.Minute
)

func cellgwACMECertSetting(nodeID int64) string { return fmt.Sprintf("cellgw.acme.cert.%d", nodeID) }
func cellgwACMEKeySetting(nodeID int64) string  { return fmt.Sprintf("cellgw.acme.key.%d", nodeID) }
func cellgwACMEAttemptSetting(nodeID int64) string {
	return fmt.Sprintf("cellgw.acme.attempt.%d", nodeID)
}

func (s *Server) cellgwACMEStoredPair(nodeID int64) (certPEM, keyPEM string) {
	certPEM, _ = db.GetSetting(s.DB, cellgwACMECertSetting(nodeID))
	keyPEM, _ = db.GetSettingSecret(s.DB, cellgwACMEKeySetting(nodeID))
	return certPEM, keyPEM
}

// acmeIssuer performs one DNS-01 issuance. Fields beyond cf are
// seams so tests can run the whole flow against fake ACME + fake
// Cloudflare HTTP servers with no real waiting.
type acmeIssuer struct {
	cf           *cloudflare.Client
	directory    string
	accountKey   crypto.Signer
	accountURI   string
	saveAccount  func(keyPEM, uri string) // persist account key/URI (settings)
	pollInterval time.Duration
	pollTimeout  time.Duration
	settle       time.Duration // extra wait after the TXT is API-visible
	httpClient   *http.Client
}

func (s *Server) newACMEIssuer(cf *cloudflare.Client) *acmeIssuer {
	dir, _ := db.GetSetting(s.DB, settingACMEDirectory)
	if strings.TrimSpace(dir) == "" {
		dir = acmeDefaultDirectory
	}
	return &acmeIssuer{
		cf:           cf,
		directory:    dir,
		pollInterval: 3 * time.Second,
		pollTimeout:  120 * time.Second,
		settle:       5 * time.Second,
		saveAccount: func(keyPEM, uri string) {
			if keyPEM != "" {
				_ = db.SetSettingSecret(s.DB, settingACMEAccountKey, keyPEM)
			}
			if uri != "" {
				_ = db.SetSetting(s.DB, settingACMEAccountURI, uri)
			}
		},
	}
}

// loadAccountKey returns the account key the factory/runner prepared
// (loaded from settings, or freshly generated + persisted there).
func (iss *acmeIssuer) loadAccountKey() (crypto.Signer, error) {
	if iss.accountKey != nil {
		return iss.accountKey, nil
	}
	return nil, fmt.Errorf("ACME 账户密钥未初始化")
}

// issue runs the full DNS-01 flow for domain and returns the PEM pair
// (leaf+chain, key). zoneHintID/zoneHintName come from the profile's
// earlier A-record sync when available.
func (iss *acmeIssuer) issue(ctx context.Context, domain, zoneHintID, zoneHintName string) (certPEM, keyPEM []byte, err error) {
	key, err := iss.loadAccountKey()
	if err != nil {
		return nil, nil, err
	}
	client := &acme.Client{Key: key, DirectoryURL: iss.directory, HTTPClient: iss.httpClient}

	// Account: reuse the persisted URI; fall back to key-based lookup,
	// then register.
	acctURI := iss.accountURI
	if acctURI != "" {
		if _, err := client.GetReg(ctx, acctURI); err != nil {
			acctURI = ""
		}
	}
	if acctURI == "" {
		if acct, err := client.GetReg(ctx, ""); err == nil && acct.URI != "" {
			acctURI = acct.URI
		}
	}
	if acctURI == "" {
		acct, err := client.Register(ctx, &acme.Account{}, acme.AcceptTOS)
		if err != nil {
			return nil, nil, fmt.Errorf("向证书机构注册 ACME 账户失败：%w", err)
		}
		acctURI = acct.URI
	}
	if iss.saveAccount != nil {
		iss.saveAccount("", acctURI)
	}

	// Zone: the profile's A-record sync usually already resolved it.
	zoneID := ""
	if zoneHintID != "" && zoneHintName != "" &&
		(domain == zoneHintName || strings.HasSuffix(domain, "."+zoneHintName)) {
		zoneID = zoneHintID
	}
	if zoneID == "" {
		zoneID, err = iss.resolveZone(ctx, domain)
		if err != nil {
			return nil, nil, err
		}
	}

	order, err := client.AuthorizeOrder(ctx, acme.DomainIDs(domain))
	if err != nil {
		return nil, nil, fmt.Errorf("向证书机构下单失败：%w", err)
	}

	// Challenges: write every pending DNS-01 TXT first, wait for
	// visibility, then accept. TXT records are always cleaned up.
	txtName := "_acme-challenge." + domain
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = iss.cf.DeleteTXTRecords(cctx, zoneID, txtName)
	}()
	for _, authzURL := range order.AuthzURLs {
		authz, err := client.GetAuthorization(ctx, authzURL)
		if err != nil {
			return nil, nil, fmt.Errorf("读取域名验证信息失败：%w", err)
		}
		if authz.Status == acme.StatusValid {
			continue
		}
		var chal *acme.Challenge
		for _, c := range authz.Challenges {
			if c.Type == "dns-01" {
				chal = c
				break
			}
		}
		if chal == nil {
			return nil, nil, fmt.Errorf("证书机构没有给 %s 提供 DNS 验证方式", domain)
		}
		recVal, err := client.DNS01ChallengeRecord(chal.Token)
		if err != nil {
			return nil, nil, fmt.Errorf("生成 DNS 验证值失败：%w", err)
		}
		if _, err := iss.cf.UpsertTXTRecord(ctx, zoneID, txtName, recVal); err != nil {
			return nil, nil, fmt.Errorf("往 Cloudflare 写验证 TXT 记录失败：%w", err)
		}
		if err := iss.waitTXTVisible(ctx, zoneID, txtName, recVal); err != nil {
			return nil, nil, err
		}
		if _, err := client.Accept(ctx, chal); err != nil {
			return nil, nil, fmt.Errorf("提交 DNS 验证失败：%w", err)
		}
	}

	// Wait for the order to become ready/valid.
	deadline := time.Now().Add(iss.pollTimeout + 60*time.Second)
	for {
		o, err := client.GetOrder(ctx, order.URI)
		if err == nil {
			order = o
		}
		switch order.Status {
		case acme.StatusValid:
			// Already valid on a fresh order means a previous attempt
			// finalized with a CSR whose key we no longer have (crash
			// between finalize and store). The pair is unrecoverable;
			// say so loudly instead of storing a mismatched pair.
			return nil, nil, fmt.Errorf("订单已签发但本机没有对应私钥（上次签发中途中断）：请在卡片上点「重新签发」重新走一遍")
		case acme.StatusReady:
			return iss.finalize(ctx, client, order, domain)
		case acme.StatusInvalid:
			if order.Error != nil {
				return nil, nil, fmt.Errorf("证书机构拒绝签发：%s", order.Error.Detail)
			}
			return nil, nil, fmt.Errorf("证书机构拒绝签发（订单失效，常见原因：TXT 验证值未被查到或域名不归本账户）")
		}
		if time.Now().After(deadline) {
			return nil, nil, fmt.Errorf("等证书机构确认超时（订单状态 %s）：请稍后在卡片上点「重新签发」", order.Status)
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(iss.pollInterval):
		}
	}
}

func (iss *acmeIssuer) finalize(ctx context.Context, client *acme.Client, order *acme.Order, domain string) (certPEM, keyPEM []byte, err error) {
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("生成证书私钥失败：%w", err)
	}
	tmpl := &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: domain},
		DNSNames:           []string{domain},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, tmpl, certKey)
	if err != nil {
		return nil, nil, fmt.Errorf("生成证书请求失败：%w", err)
	}
	der, _, err := client.CreateOrderCert(ctx, order.FinalizeURL, csrDER, true)
	if err != nil {
		return nil, nil, fmt.Errorf("提交证书请求失败：%w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(certKey)
	if err != nil {
		return nil, nil, err
	}
	var cb strings.Builder
	for _, b := range der {
		_ = pem.Encode(&cb, &pem.Block{Type: "CERTIFICATE", Bytes: b})
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return []byte(cb.String()), keyPEM, nil
}

// waitTXTVisible polls the Cloudflare API until the challenge TXT is
// listed with the wanted value, then gives public DNS a settle window
// (best effort: LE does its own lookup and reports the real error).
func (iss *acmeIssuer) waitTXTVisible(ctx context.Context, zoneID, name, want string) error {
	deadline := time.Now().Add(iss.pollTimeout)
	for {
		recs, err := iss.cf.ListRecordsByName(ctx, zoneID, "TXT", name)
		if err == nil {
			for _, r := range recs {
				if r.Content == want {
					if iss.settle > 0 {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(iss.settle):
						}
					}
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Cloudflare 上的验证 TXT 记录迟迟查不到：请确认 Token 对该域名有 DNS 编辑权限")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(iss.pollInterval):
		}
	}
}

// resolveZone walks domain suffixes until Cloudflare resolves one as
// a zone visible to the token (gw.example.com → example.com).
func (iss *acmeIssuer) resolveZone(ctx context.Context, domain string) (string, error) {
	parts := strings.Split(domain, ".")
	for i := 0; i+2 <= len(parts); i++ {
		cand := strings.Join(parts[i:], ".")
		if id, err := iss.cf.ResolveZoneID(ctx, cand); err == nil {
			return id, nil
		}
	}
	return "", fmt.Errorf("在 Cloudflare 账户里找不到 %s 所属的域名（Zone）：请确认该域名托管在已配置的 Cloudflare 账户下", domain)
}

// --- Issuance orchestration ----------------------------------------------

// mutateCellgwProfile loads the node's stored config, applies fn to
// its first (default) profile, and stores the document back with the
// enabled flag untouched.
func (s *Server) mutateCellgwProfile(nodeID int64, fn func(*cellgw.ProfileConfig)) (cellgw.ProfileConfig, error) {
	enabled, raw, err := db.GetCellgwConfig(s.DB, nodeID)
	if err != nil {
		return cellgw.ProfileConfig{}, err
	}
	var cfg cellgw.NodeConfig
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return cellgw.ProfileConfig{}, fmt.Errorf("已存配置无法解析: %w", err)
		}
	}
	if len(cfg.Profiles) == 0 {
		cfg.Profiles = []cellgw.ProfileConfig{cellgw.DefaultProfile()}
	}
	fn(&cfg.Profiles[0])
	out, err := json.Marshal(cfg)
	if err != nil {
		return cellgw.ProfileConfig{}, err
	}
	if err := db.SetCellgwConfig(s.DB, nodeID, enabled, string(out)); err != nil {
		return cellgw.ProfileConfig{}, err
	}
	return cfg.Profiles[0], nil
}

func (s *Server) cellgwProfile(nodeID int64) (cellgw.ProfileConfig, bool) {
	_, raw, err := db.GetCellgwConfig(s.DB, nodeID)
	if err != nil || raw == "" {
		return cellgw.ProfileConfig{}, false
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil || len(cfg.Profiles) == 0 {
		return cellgw.ProfileConfig{}, false
	}
	return cfg.Profiles[0], true
}

// acmeNeedsIssue decides whether the stored pair should be (re)issued
// for this profile: no pair, unparsable pair, wrong domain, inside
// the renewal window, or profile bookkeeping drifted from the pair.
func acmeNeedsIssue(p cellgw.ProfileConfig, certPEM string, lastAttempt time.Time) bool {
	if p.CertSourceOrDefault() != cellgw.CertSourceACME || p.Domain == "" {
		return false
	}
	if p.ACMEState == cellgw.ACMEStateFailed && time.Since(lastAttempt) < acmeFailureBackoff {
		return false // don't hammer the CA; the card offers a manual retry
	}
	if certPEM == "" {
		return true
	}
	st, err := cellgw.CertStatusFromPEM([]byte(certPEM))
	if err != nil {
		return true
	}
	if !cellgw.CertCoversDomain([]byte(certPEM), p.Domain) {
		return true
	}
	if st.DaysLeft < acmeRenewBeforeDays {
		return true
	}
	if p.ACMEFingerprint != "" && p.ACMEFingerprint != st.Fingerprint {
		return true
	}
	return false
}

// kickCellgwACME starts an asynchronous issuance for the node when
// one is needed (or forced). Safe to call on every save.
func (s *Server) kickCellgwACME(nodeID int64, force bool) {
	p, ok := s.cellgwProfile(nodeID)
	if !ok || p.CertSourceOrDefault() != cellgw.CertSourceACME || p.Domain == "" {
		return
	}
	if !force {
		certPEM, _ := s.cellgwACMEStoredPair(nodeID)
		var lastAttempt time.Time
		if v, _ := db.GetSetting(s.DB, cellgwACMEAttemptSetting(nodeID)); v != "" {
			var unix int64
			_, _ = fmt.Sscanf(v, "%d", &unix)
			lastAttempt = time.Unix(unix, 0)
		}
		if !acmeNeedsIssue(p, certPEM, lastAttempt) {
			return
		}
	}
	s.acmeMu.Lock()
	if s.acmeFlights == nil {
		s.acmeFlights = map[int64]bool{}
	}
	if s.acmeFlights[nodeID] {
		s.acmeMu.Unlock()
		return
	}
	s.acmeFlights[nodeID] = true
	s.acmeMu.Unlock()
	go func() {
		defer func() {
			s.acmeMu.Lock()
			delete(s.acmeFlights, nodeID)
			s.acmeMu.Unlock()
		}()
		s.runCellgwACME(nodeID)
	}()
}

// runCellgwACME performs one issuance attempt, persisting every state
// transition onto the profile so the card always shows the truth
// (issuing / ready / failed + the real reason).
func (s *Server) runCellgwACME(nodeID int64) {
	p, ok := s.cellgwProfile(nodeID)
	if !ok || p.CertSourceOrDefault() != cellgw.CertSourceACME || p.Domain == "" {
		return
	}
	_ = db.SetSetting(s.DB, cellgwACMEAttemptSetting(nodeID), fmt.Sprintf("%d", time.Now().Unix()))
	if _, err := s.mutateCellgwProfile(nodeID, func(mp *cellgw.ProfileConfig) {
		mp.ACMEState = cellgw.ACMEStateIssuing
		mp.ACMEError = ""
	}); err != nil {
		log.Printf("cellgw acme: node %d mark issuing: %v", nodeID, err)
		return
	}
	fail := func(err error) {
		log.Printf("cellgw acme: node %d issuance failed: %v", nodeID, err)
		_, _ = s.mutateCellgwProfile(nodeID, func(mp *cellgw.ProfileConfig) {
			mp.ACMEState = cellgw.ACMEStateFailed
			mp.ACMEError = err.Error()
		})
	}
	cf, err := s.cellgwCFClient()
	if err != nil {
		fail(err)
		return
	}
	iss := s.newACMEIssuer(cf)
	// Account key bootstrap: load from settings or create + persist.
	keyPEM, _ := db.GetSettingSecret(s.DB, settingACMEAccountKey)
	if strings.TrimSpace(keyPEM) != "" {
		blk, _ := pem.Decode([]byte(keyPEM))
		if blk != nil {
			if k, err := x509.ParseECPrivateKey(blk.Bytes); err == nil {
				iss.accountKey = k
			}
		}
	}
	if iss.accountKey == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			fail(fmt.Errorf("生成 ACME 账户密钥失败：%w", err))
			return
		}
		der, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			fail(err)
			return
		}
		iss.accountKey = k
		_ = db.SetSettingSecret(s.DB, settingACMEAccountKey, string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})))
	}
	iss.accountURI, _ = db.GetSetting(s.DB, settingACMEAccountURI)

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	certPEM, keyPEMb, err := iss.issue(ctx, p.Domain, p.CFZoneID, p.CFZoneName)
	if err != nil {
		fail(err)
		return
	}
	st, err := cellgw.CertStatusFromPEM(certPEM)
	if err != nil {
		fail(fmt.Errorf("签发回来的证书解析不了：%w", err))
		return
	}
	if err := db.SetSetting(s.DB, cellgwACMECertSetting(nodeID), string(certPEM)); err != nil {
		fail(fmt.Errorf("证书存不进面板：%w", err))
		return
	}
	if err := db.SetSettingSecret(s.DB, cellgwACMEKeySetting(nodeID), string(keyPEMb)); err != nil {
		fail(fmt.Errorf("私钥存不进面板：%w", err))
		return
	}
	now := time.Now().Unix()
	if _, err := s.mutateCellgwProfile(nodeID, func(mp *cellgw.ProfileConfig) {
		mp.ACMEState = cellgw.ACMEStateReady
		mp.ACMEError = ""
		mp.ACMEIssuedAt = now
		mp.ACMECertNotAfter = st.NotAfter
		mp.ACMEFingerprint = st.Fingerprint
	}); err != nil {
		log.Printf("cellgw acme: node %d mark ready: %v", nodeID, err)
		return
	}
	// Deliver to the agent (config channel carries the pair).
	s.Hub.pushCellgwConfig(nodeID)
	log.Printf("cellgw acme: node %d cert issued for %s (expires %s)", nodeID, p.Domain, time.Unix(st.NotAfter, 0).Format("2006-01-02"))
}

// acmeEnableFailure returns "" when the ACME side is ready to enable,
// or the operator-facing reason it is not.
func (s *Server) acmeEnableFailure(nodeID int64, p cellgw.ProfileConfig) string {
	if p.ACMEState == cellgw.ACMEStateIssuing {
		return "证书正在自动签发中：请等卡片证书区显示「已就绪」后再启用"
	}
	certPEM, _ := s.cellgwACMEStoredPair(nodeID)
	if certPEM == "" {
		if p.ACMEState == cellgw.ACMEStateFailed && p.ACMEError != "" {
			return fmt.Sprintf("证书自动签发失败了，现在没有可用证书（%s）：请处理后在卡片证书区点「重新签发」，签好再启用", p.ACMEError)
		}
		return "证书还没签发：请在卡片证书区点「立即签发」，签好后再启用"
	}
	st, err := cellgw.CertStatusFromPEM([]byte(certPEM))
	if err != nil {
		return "已存的证书损坏了解析不了：请在卡片证书区点「重新签发」"
	}
	if !cellgw.CertCoversDomain([]byte(certPEM), p.Domain) {
		return fmt.Sprintf("已签的证书不包含网关域名 %s：请在卡片证书区点「重新签发」，签好后再启用", p.Domain)
	}
	if st.DaysLeft < 0 {
		return "证书已经过期：请在卡片证书区点「重新签发」，签好后再启用"
	}
	return ""
}

// cellgwACMERenewalLoop is the background renewal pass: every few
// hours, every node whose cert source is ACME gets a needs-check and
// a kick when inside the renewal window. kickCellgwACME applies the
// failure backoff, so a broken setup is retried at most twice an hour
// per node and never in a hot loop.
func (s *Server) cellgwACMERenewalLoop() {
	// First pass shortly after startup: a panel that was down across
	// the renewal window heals itself without operator action.
	select {
	case <-s.stopACME:
		return
	case <-time.After(time.Minute):
	}
	for {
		s.cellgwACMERenewalPass()
		select {
		case <-s.stopACME:
			return
		case <-time.After(6 * time.Hour):
		}
	}
}

func (s *Server) cellgwACMERenewalPass() {
	nodes, err := db.ListNodes(s.DB)
	if err != nil {
		log.Printf("cellgw acme renewal: list nodes: %v", err)
		return
	}
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if p, ok := s.cellgwProfile(n.ID); ok && p.CertSourceOrDefault() == cellgw.CertSourceACME {
			s.kickCellgwACME(n.ID, false)
		}
	}
}

// apiCellgwACMEIssue is the card's「立即签发 / 重新签发」button:
// forces an issuance attempt now (subject to the per-node flight
// guard) and returns the current state for the card to poll.
func (s *Server) apiCellgwACMEIssue(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	p, ok := s.cellgwProfile(id)
	if !ok {
		jsonErr(w, http.StatusBadRequest, "该节点还没有保存过蜂窝网关配置：请先填好网关域名并保存配置，再签发证书")
		return
	}
	if p.CertSourceOrDefault() != cellgw.CertSourceACME {
		jsonErr(w, http.StatusBadRequest, "证书来源不是「自动签发」：请先在高级设置里把证书来源切到自动签发并保存")
		return
	}
	if p.Domain == "" {
		jsonErr(w, http.StatusBadRequest, "网关域名还没填：证书是签给域名的，请先填网关域名并保存")
		return
	}
	if !s.cellgwCFConfigured() {
		jsonErr(w, http.StatusBadRequest, "未配置 Cloudflare API Token：自动签发要用它写 DNS 验证记录，请先到落地仓库的 CF 同步设置里配置")
		return
	}
	s.kickCellgwACME(id, true)
	p2, _ := s.cellgwProfile(id)
	jsonOK(w, map[string]any{"ok": true, "state": p2.ACMEState, "domain": p.Domain})
}
