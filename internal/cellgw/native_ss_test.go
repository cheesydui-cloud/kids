package cellgw

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// Independent minimal Shadowsocks AEAD server for the native
// fallback tests. It deliberately re-implements framing from the
// primitives (not via ssConn) so a framing bug in the client cannot
// mirror itself in the server and pass unnoticed.
type ssTestServer struct {
	method   string
	password string
	keyLen   int
	target   []byte // first chunk payload (target addr), captured
}

func (s *ssTestServer) aeadFor(salt []byte) (interface {
	Seal(dst, nonce, plaintext, additionalData []byte) []byte
	Open(dst, nonce, ciphertext, additionalData []byte) ([]byte, error)
	NonceSize() int
	Overhead() int
}, error,
) {
	sub, err := ssSubkey(ssMasterKey(s.password, s.keyLen), salt, s.keyLen)
	if err != nil {
		return nil, err
	}
	a, err := ssAEAD(s.method, sub)
	if err != nil {
		return nil, err
	}
	return a, nil
}

func nonceInc(n []byte) {
	for i := range n {
		n[i]++
		if n[i] != 0 {
			break
		}
	}
}

func (s *ssTestServer) readChunk(r io.Reader, a interface {
	Open(dst, nonce, ciphertext, additionalData []byte) ([]byte, error)
	NonceSize() int
	Overhead() int
}, nonce []byte) ([]byte, error) {
	sealedLen := make([]byte, 2+a.Overhead())
	if _, err := io.ReadFull(r, sealedLen); err != nil {
		return nil, err
	}
	lb, err := a.Open(nil, nonce, sealedLen, nil)
	if err != nil {
		return nil, err
	}
	nonceInc(nonce)
	n := int(binary.BigEndian.Uint16(lb))
	sealed := make([]byte, n+a.Overhead())
	if _, err := io.ReadFull(r, sealed); err != nil {
		return nil, err
	}
	plain, err := a.Open(nil, nonce, sealed, nil)
	if err != nil {
		return nil, err
	}
	nonceInc(nonce)
	return plain, nil
}

func (s *ssTestServer) writeChunk(w io.Writer, a interface {
	Seal(dst, nonce, plaintext, additionalData []byte) []byte
	NonceSize() int
}, nonce []byte, payload []byte) error {
	var lb [2]byte
	binary.BigEndian.PutUint16(lb[:], uint16(len(payload)))
	if _, err := w.Write(a.Seal(nil, nonce, lb[:], nil)); err != nil {
		return err
	}
	nonceInc(nonce)
	if _, err := w.Write(a.Seal(nil, nonce, payload, nil)); err != nil {
		return err
	}
	nonceInc(nonce)
	return nil
}

// serve handles one connection: read target chunk, then echo every
// following chunk back.
func (s *ssTestServer) serve(c net.Conn) {
	defer c.Close()
	saltC := make([]byte, s.keyLen)
	if _, err := io.ReadFull(c, saltC); err != nil {
		return
	}
	aeadIn, err := s.aeadFor(saltC)
	if err != nil {
		return
	}
	rnonce := make([]byte, aeadIn.NonceSize())
	target, err := s.readChunk(c, aeadIn, rnonce)
	if err != nil {
		return
	}
	s.target = target
	saltS := make([]byte, s.keyLen)
	if _, err := rand.Read(saltS); err != nil {
		return
	}
	if _, err := c.Write(saltS); err != nil {
		return
	}
	aeadOut, err := s.aeadFor(saltS)
	if err != nil {
		return
	}
	wnonce := make([]byte, aeadOut.NonceSize())
	for {
		payload, err := s.readChunk(c, aeadIn, rnonce)
		if err != nil {
			return
		}
		if err := s.writeChunk(c, aeadOut, wnonce, payload); err != nil {
			return
		}
	}
}

func runSSTestServer(t *testing.T, method, password string) (*ssTestServer, string) {
	t.Helper()
	srv := &ssTestServer{method: method, password: password, keyLen: ssMethodKeyLen[method]}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.serve(c)
		}
	}()
	return srv, ln.Addr().String()
}

func TestNativeSSRoundTrip(t *testing.T) {
	// The round trip runs a real SS server on loopback; the exit
	// guard (audit A5) rightly refuses loopback servers in
	// production, so relax the predicate for this test only — the
	// guard itself is covered by TestExitServerGuardBlocksLocal.
	old := exitIPBlocked
	exitIPBlocked = func(net.IP) bool { return false }
	defer func() { exitIPBlocked = old }()
	for _, method := range []string{"aes-256-gcm", "chacha20-ietf-poly1305", "aes-128-gcm"} {
		t.Run(method, func(t *testing.T) {
			srv, addr := runSSTestServer(t, method, "test-password")
			host, port, _ := net.SplitHostPort(addr)
			link := fmt.Sprintf("ss://%s@%s:%s#t", b64urlEncode(method+":"+"test-password"), host, port)
			d, err := NativeDialerForLink(link)
			if err != nil {
				t.Fatalf("NativeDialerForLink: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := d.DialContext(ctx, "tcp", "example.com:443")
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			msg := []byte("hello-native-ss")
			if _, err := conn.Write(msg); err != nil {
				t.Fatalf("write: %v", err)
			}
			buf := make([]byte, len(msg))
			if _, err := io.ReadFull(conn, buf); err != nil {
				t.Fatalf("read: %v", err)
			}
			if string(buf) != string(msg) {
				t.Fatalf("echo = %q, want %q", buf, msg)
			}
			// Server must have received the target addr for example.com:443
			// (ATYP 0x03 + len + host + port BE).
			want := append([]byte{0x03, byte(len("example.com"))}, []byte("example.com")...)
			want = append(want, 0x01, 0xBB) // 443
			if string(srv.target) != string(want) {
				t.Fatalf("target chunk = %x, want %x", srv.target, want)
			}
		})
	}
}

func b64urlEncode(s string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}

func TestNativeDialerRefusals(t *testing.T) {
	cases := map[string]string{
		"vless needs sing-box":  "vless://11111111-2222-3333-4444-555555555555@203.0.113.30:443#x",
		"hy2 needs sing-box":    "hysteria2://pw@203.0.113.30:443#x",
		"2022 method needs sb":  "ss://MjAyMi1ibGFrZTMtYWVzLTEyOC1nY206cGFzcw@203.0.113.30:8388#x",
		"ss plugin needs sb":    "ss://YWVzLTI1Ni1nY206cGFzcw@203.0.113.30:8388?plugin=v2ray-plugin#x",
		"unsupported ss method": "ss://YWVzLTE5Mi1nY206cGFzcw@203.0.113.30:8388#x",
	}
	for name, link := range cases {
		if _, err := NativeDialerForLink(link); err == nil {
			t.Errorf("%s: NativeDialerForLink(%q) succeeded, want refusal", name, link)
		} else if !strings.Contains(err.Error(), "sing-box") && !strings.Contains(err.Error(), "singbox") {
			t.Errorf("%s: error should name sing-box as the missing piece, got %v", name, err)
		}
	}
	// socks links are natively fine.
	if _, err := NativeDialerForLink("socks5://127.0.0.1:1080"); err != nil {
		t.Errorf("socks native: %v", err)
	}
}
