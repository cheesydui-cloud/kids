package cellgw

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

// selfSignedCertPEM mints a self-signed server cert for domain valid
// for days, returning (certPEM, keyPEM).
func selfSignedCertPEM(t *testing.T, domain string, days int) ([]byte, []byte) {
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
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// v0.25.5: save/enable validation split. Saving a config must not
// require a certificate (the cert may not exist yet — ACME issuance
// is triggered BY the save), while the launch validation (Validate)
// keeps requiring one, with a message that matches the cert source.

func saveValidProfile() ProfileConfig {
	p := DefaultProfile()
	p.Domain = "gw.example.com"
	p.GatewayIP = "203.0.113.10"
	return p
}

func TestValidateForSaveAllowsMissingCert(t *testing.T) {
	p := saveValidProfile()
	p.CertFile, p.KeyFile = "", ""
	if err := p.ValidateForSave(); err != nil {
		t.Fatalf("ValidateForSave without cert paths: %v", err)
	}
	err := p.Validate()
	if err == nil || !strings.Contains(err.Error(), "证书或私钥文件路径没有填") {
		t.Fatalf("Validate without cert paths = %v, want the manual cert error", err)
	}
}

func TestValidateACMEWithoutDeliveredCert(t *testing.T) {
	p := saveValidProfile()
	p.CertSource = CertSourceACME
	p.CertFile, p.KeyFile = "", ""
	if err := p.ValidateForSave(); err != nil {
		t.Fatalf("ValidateForSave (acme, no paths): %v", err)
	}
	err := p.Validate()
	if err == nil || !strings.Contains(err.Error(), "自动签发") {
		t.Fatalf("Validate (acme, no paths) = %v, want the acme delivery error", err)
	}
	// Once the daemon points the paths at the delivered pair, the
	// launch validation passes.
	p.CertFile, p.KeyFile = "/var/lib/cellgw/cert.pem", "/var/lib/cellgw/key.pem"
	if err := p.Validate(); err != nil {
		t.Fatalf("Validate (acme, paths set): %v", err)
	}
}

func TestCertStatusFromPEMAndCoverage(t *testing.T) {
	certPEM, _ := selfSignedCertPEM(t, "gw.example.com", 90)
	st, err := CertStatusFromPEM(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Present || st.Fingerprint == "" || st.NotAfter == 0 {
		t.Fatalf("status = %+v", st)
	}
	if st.DaysLeft < 88 || st.DaysLeft > 90 {
		t.Fatalf("days_left = %d, want ~90", st.DaysLeft)
	}
	if !CertCoversDomain(certPEM, "gw.example.com") {
		t.Fatal("cert should cover gw.example.com")
	}
	if CertCoversDomain(certPEM, "other.example.com") {
		t.Fatal("cert must not cover other.example.com")
	}
	if _, err := CertStatusFromPEM([]byte("not a pem")); err == nil {
		t.Fatal("garbage PEM must error")
	}
}
