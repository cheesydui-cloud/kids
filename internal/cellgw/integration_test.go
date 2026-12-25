package cellgw

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// --- test PKI helpers ---------------------------------------------------

type testPKI struct {
	caPool *x509.CertPool
	caCert *x509.Certificate
	caKey  *rsa.PrivateKey
	dir    string
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "cellgw test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testPKI{caPool: pool, caCert: cert, caKey: key, dir: t.TempDir()}
}

// leaf writes a cert/key pair for name into the temp dir and returns paths.
func (p *testPKI) leaf(t *testing.T, name string) (certFile, keyFile string, pair tls.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	certFile = filepath.Join(p.dir, name+".crt")
	keyFile = filepath.Join(p.dir, name+".key")
	if err := os.WriteFile(certFile, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pair, err = tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, pair
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// mapDialer is a test exit: it asserts the target host and connects to a
// fixed loopback address instead (fake DNS names don't resolve via the OS).
type mapDialer struct {
	to   string
	seen string
}

func (d *mapDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(addr)
	d.seen = host
	var nd net.Dialer
	return nd.DialContext(ctx, network, d.to)
}
func (d *mapDialer) Kind() string { return "test" }

// TestIntegrationEndToEnd brings up the whole child locally: DoT answers
// (foreign → gateway IP, domestic → real IP) and a taken-over TLS
// connection whose SNI routes it to a fake target site that echoes.
func TestIntegrationEndToEnd(t *testing.T) {
	pki := newTestPKI(t)
	gwCert, gwKey, _ := pki.leaf(t, "gw.test")
	_, _, targetPair := pki.leaf(t, "example.test")

	// Fake target site: TLS echo server.
	targetLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{targetPair}})
	if err != nil {
		t.Fatal(err)
	}
	defer targetLn.Close()
	targetPort := targetLn.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := targetLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c) // echo
			}(c)
		}
	}()

	dotPort := freePort(t)
	takeoverPort := freePort(t)

	cn := &fakeResolver{answers: map[string][]net.IP{
		"www.baidu.com": {net.ParseIP("110.242.68.3")},
	}}
	foreign := &fakeResolver{answers: map[string][]net.IP{
		"example.test": {net.ParseIP("93.184.216.34")},
	}}

	cfg := DefaultProfile()
	cfg.Domain = "gw.test"
	cfg.GatewayIP = "127.0.0.1"
	cfg.ClientCIDRs = []string{"127.0.0.0/8"}
	cfg.CertFile, cfg.KeyFile = gwCert, gwKey
	cfg.DoTAddr = fmt.Sprintf("127.0.0.1:%d", dotPort)
	cfg.TakeoverAddr = fmt.Sprintf("127.0.0.1:%d", takeoverPort)

	sets := RuleSets{
		GeositeCN: NewDomainSet("baidu.com"),
		Ads:       NewDomainSet("doubleclick.net"),
		GeoIPCN:   NewCIDRSet("101.0.0.0/8"),
	}
	engine := NewEngine(cfg, sets, cn, foreign)
	certs := NewCertStore(gwCert, gwKey)
	servers, err := engine.StartServers(certs.DoTTLSConfig())
	if err != nil {
		t.Fatalf("start dns servers: %v", err)
	}
	defer servers.Shutdown()

	md := &mapDialer{to: fmt.Sprintf("127.0.0.1:%d", targetPort)}
	proxy := NewProxy(cfg, engine, func() ExitDialer { return md })
	proxy.originalPort = func(net.Conn) (int, error) { return targetPort, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = proxy.ListenAndServe(ctx) }()
	time.Sleep(100 * time.Millisecond)

	// --- DoT: foreign name → gateway IP ---
	dotClient := &dns.Client{
		Net:       "tcp-tls",
		TLSConfig: &tls.Config{ServerName: "gw.test", RootCAs: pki.caPool},
		Timeout:   5 * time.Second,
	}
	dotAddr := fmt.Sprintf("127.0.0.1:%d", dotPort)

	q := new(dns.Msg)
	q.SetQuestion("example.test.", dns.TypeA)
	resp, _, err := dotClient.Exchange(q, dotAddr)
	if err != nil {
		t.Fatalf("DoT exchange (foreign): %v", err)
	}
	if ip := firstA(resp); ip == nil || ip.String() != "127.0.0.1" {
		t.Fatalf("foreign DoT answer = %v, want gateway 127.0.0.1", ip)
	}

	// --- DoT: domestic name → real IP via CN upstream ---
	q2 := new(dns.Msg)
	q2.SetQuestion("www.baidu.com.", dns.TypeA)
	resp2, _, err := dotClient.Exchange(q2, dotAddr)
	if err != nil {
		t.Fatalf("DoT exchange (domestic): %v", err)
	}
	if ip := firstA(resp2); ip == nil || ip.String() != "110.242.68.3" {
		t.Fatalf("domestic DoT answer = %v, want 110.242.68.3", ip)
	}

	// --- Takeover: TLS connection to the gateway with SNI example.test ---
	tlsConn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", takeoverPort), &tls.Config{
		ServerName: "example.test",
		RootCAs:    pki.caPool,
	})
	if err != nil {
		t.Fatalf("takeover dial: %v", err)
	}
	defer tlsConn.Close()
	if _, err := tlsConn.Write([]byte("hello-cellgw")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("hello-cellgw"))
	if _, err := io.ReadFull(tlsConn, buf); err != nil {
		t.Fatalf("takeover echo read: %v", err)
	}
	if string(buf) != "hello-cellgw" {
		t.Fatalf("echo mismatch: %q", buf)
	}
	// Audit M3: the exit is dialed BY VALIDATED IP, never by name —
	// the dial must consume the same resolution ValidateTarget checked.
	if md.seen != "93.184.216.34" {
		t.Fatalf("exit dialed host %q, want validated IP 93.184.216.34", md.seen)
	}
	snap := engine.Counters.Snapshot()
	if snap.TakeoverConns < 1 || snap.GatewayAnswers < 1 || snap.DirectAnswers < 1 {
		t.Fatalf("counters off: %+v", snap)
	}
	t.Logf("integration OK: counters=%+v", snap)
}
