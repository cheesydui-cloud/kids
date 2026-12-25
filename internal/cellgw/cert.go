package cellgw

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// CertStatus is the panel-facing view of the gateway certificate.
type CertStatus struct {
	Present     bool   `json:"present"`
	Subject     string `json:"subject,omitempty"`
	DNSNames    string `json:"dns_names,omitempty"`
	NotAfter    int64  `json:"not_after,omitempty"` // unix seconds
	DaysLeft    int    `json:"days_left"`
	Fingerprint string `json:"fingerprint,omitempty"` // sha256 hex of DER
	// ACMEState describes where this loaded pair came from, as far as
	// the node knows: "manual" for operator-placed files. Panel-issued
	// (ACME) pairs are tracked panel-side on the profile (ACMEState
	// there) and reconciled against this status' fingerprint.
	ACMEState string `json:"acme_state"`
	LastError string `json:"last_error,omitempty"`
}

// CertStore loads the gateway keypair from disk and hot-reloads it when
// the files change (checked on each handshake, cheap stat). The private
// key never leaves the node (design §5).
type CertStore struct {
	certFile string
	keyFile  string

	mu      sync.Mutex
	cert    *tls.Certificate
	modCert time.Time
	modKey  time.Time
	status  CertStatus
}

func NewCertStore(certFile, keyFile string) *CertStore {
	return &CertStore{certFile: certFile, keyFile: keyFile, status: CertStatus{ACMEState: "manual"}}
}

// TLSConfig returns a tls.Config whose GetCertificate serves the
// current keypair, reloading from disk when the files changed.
func (s *CertStore) TLSConfig() *tls.Config {
	_ = s.reloadIfChanged()
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if err := s.reloadIfChanged(); err != nil {
				return nil, err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.cert == nil {
				return nil, errors.New("cellgw: no certificate loaded")
			}
			return s.cert, nil
		},
	}
}

// DoTTLSConfig is the TLS config for the DoT listener (RFC 7858):
// the base config plus the "dot" ALPN protocol. It exists separately
// from TLSConfig on purpose. iOS's DoT client requires ALPN
// negotiation and aborts the handshake when the server selects no
// protocol; Go clients (everything the drills ever used) don't care —
// which is exactly how a real iPhone could be locked out while every
// test stayed green (v0.25.7 main suspect). The takeover proxy is NOT
// a consumer: it never terminates TLS (it relays raw bytes by peeked
// SNI), and any future TLS-terminating consumer of TLSConfig must not
// inherit "dot" — announcing it on an ordinary HTTPS endpoint would
// corrupt h2 negotiation there.
func (s *CertStore) DoTTLSConfig() *tls.Config {
	cfg := s.TLSConfig()
	cfg.NextProtos = []string{"dot"}
	return cfg
}

// Status returns the last-known certificate status.
func (s *CertStore) Status() CertStatus {
	_ = s.reloadIfChanged()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *CertStore) reloadIfChanged() error {
	ci, err1 := os.Stat(s.certFile)
	ki, err2 := os.Stat(s.keyFile)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err1 != nil || err2 != nil {
		s.status = CertStatus{ACMEState: "manual", LastError: fmt.Sprintf("stat cert/key: %v / %v", err1, err2)}
		return fmt.Errorf("cellgw: stat cert/key: %v / %v", err1, err2)
	}
	if s.cert != nil && ci.ModTime().Equal(s.modCert) && ki.ModTime().Equal(s.modKey) {
		return nil
	}
	pair, err := tls.LoadX509KeyPair(s.certFile, s.keyFile)
	if err != nil {
		s.status.LastError = err.Error()
		return fmt.Errorf("cellgw: load keypair: %w", err)
	}
	s.cert = &pair
	s.modCert, s.modKey = ci.ModTime(), ki.ModTime()
	s.status = certStatusOf(&pair)
	return nil
}

func certStatusOf(pair *tls.Certificate) CertStatus {
	st := CertStatus{ACMEState: "manual"}
	if len(pair.Certificate) == 0 {
		st.LastError = "empty certificate chain"
		return st
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		st.LastError = err.Error()
		return st
	}
	st.Present = true
	st.Subject = leaf.Subject.String()
	st.NotAfter = leaf.NotAfter.Unix()
	st.DaysLeft = int(time.Until(leaf.NotAfter).Hours() / 24)
	st.Fingerprint = sha256Hex(leaf.Raw)
	for i, n := range leaf.DNSNames {
		if i > 0 {
			st.DNSNames += ","
		}
		st.DNSNames += n
	}
	return st
}

// CertStatusFromPEM parses the first CERTIFICATE block of a PEM chain
// and reports the same status shape CertStore produces for a loaded
// pair. Used by the panel (for the cert it issued and stored) and by
// the agent (for the pair the panel delivered), so both sides compute
// fingerprint / expiry from the same code and can be reconciled.
func CertStatusFromPEM(certPEM []byte) (CertStatus, error) {
	rest := certPEM
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			return CertStatus{}, errors.New("PEM 里没有证书块")
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		leaf, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return CertStatus{}, fmt.Errorf("证书解析失败: %w", err)
		}
		st := CertStatus{Present: true}
		st.Subject = leaf.Subject.String()
		st.NotAfter = leaf.NotAfter.Unix()
		st.DaysLeft = int(time.Until(leaf.NotAfter).Hours() / 24)
		st.Fingerprint = sha256Hex(leaf.Raw)
		for i, n := range leaf.DNSNames {
			if i > 0 {
				st.DNSNames += ","
			}
			st.DNSNames += n
		}
		return st, nil
	}
}

// CertCoversDomain reports whether the certificate named by the PEM
// chain is valid for domain (exact SAN match, case-insensitive).
func CertCoversDomain(certPEM []byte, domain string) bool {
	st, err := CertStatusFromPEM(certPEM)
	if err != nil || st.DNSNames == "" {
		return false
	}
	for _, n := range strings.Split(st.DNSNames, ",") {
		if strings.EqualFold(strings.TrimSpace(n), strings.TrimSpace(domain)) {
			return true
		}
	}
	return false
}

// CertPEMHasPair is a small helper for the agent's preflight: does the
// file at path parse as a PEM block at all?
func CertPEMHasPair(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	blk, _ := pem.Decode(b)
	return blk != nil
}

// --- ACME (design §5) ---------------------------------------------------
//
// Since v0.25.5 the ACME DNS-01 automation lives on the PANEL
// (internal/server/cellgw_acme.go): the panel holds the Cloudflare
// credentials, issues via Let's Encrypt, stores the pair, and
// delivers it to the agent over the config channel; the agent only
// loads files (CertStore above) and never talks ACME itself. The
// ACMECertifier interface stays as the child-side seam for a possible
// future on-node issuer.

// ACMECertifier obtains/renews the gateway certificate via ACME DNS-01.
type ACMECertifier interface {
	// Obtain ensures a valid certificate for domain exists at the
	// cert/key paths, renewing when inside the renewal window.
	Obtain(domain, certFile, keyFile string) (CertStatus, error)
}

// StubACME is a placeholder for an on-node issuer. Obtain always
// reports the not-implemented state — it must never pretend to have
// run. (Panel-side issuance is the shipped path; see above.)
type StubACME struct{}

// ErrACNotImplemented is returned by StubACME.Obtain.
var ErrACNotImplemented = errors.New("cellgw: on-node ACME is not implemented (issuance happens on the panel)")

func (StubACME) Obtain(domain, certFile, keyFile string) (CertStatus, error) {
	return CertStatus{ACMEState: "manual"}, ErrACNotImplemented
}
