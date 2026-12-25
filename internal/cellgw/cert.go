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
	// ACMEState describes the (future) ACME automation: "manual" in
	// phase 1 — certificates are provisioned by the operator; the
	// DNS-01 implementation is a stub (see ACMECertifier).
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
// Phase 1 ships the interface and status fields only: certificates are
// placed on the node by the operator (or by the panel's existing
// Cloudflare tooling) and hot-loaded by CertStore. The DNS-01
// automation is a deliberate stub — it must never pretend to have run.

// ACMECertifier obtains/renews the gateway certificate via ACME DNS-01.
type ACMECertifier interface {
	// Obtain ensures a valid certificate for domain exists at the
	// cert/key paths, renewing when inside the renewal window.
	Obtain(domain, certFile, keyFile string) (CertStatus, error)
}

// StubACME is the phase-1 placeholder. Obtain always reports the
// not-implemented state so the panel can show "manual certificate"
// instead of a fake success.
type StubACME struct{}

// ErrACNotImplemented is returned by StubACME.Obtain.
var ErrACNotImplemented = errors.New("cellgw: ACME DNS-01 automation is not implemented yet (phase 1 uses operator-provisioned certificates)")

func (StubACME) Obtain(domain, certFile, keyFile string) (CertStatus, error) {
	return CertStatus{ACMEState: "manual"}, ErrACNotImplemented
}
