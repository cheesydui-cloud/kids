package cellgw

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/net/proxy"
)

// Native fallback exit ("原生兼容模式"): when no sing-box binary is
// available on the node, ss:// links with classic AEAD methods and
// socks:// links are still dialed natively so the gateway keeps a
// working exit. Everything else (vless/vmess/trojan/hy2/tuic, ss
// plugins, 2022-edition methods) genuinely needs sing-box and errors
// out naming the gap — it must never silently degrade to direct.

var ssMethodKeyLen = map[string]int{
	"aes-128-gcm":            16,
	"aes-256-gcm":            32,
	"chacha20-ietf-poly1305": 32,
}

// NativeDialerForLink builds the native fallback dialer for a link,
// or explains precisely why the link cannot run natively.
func NativeDialerForLink(link string) (ExitDialer, error) {
	scheme := linkScheme(link)
	switch scheme {
	case "ss":
		u, err := url.Parse(link)
		if err != nil {
			return nil, fmt.Errorf("ss link: %w", err)
		}
		l, err := parseSSLink(u)
		if err != nil {
			return nil, err
		}
		if l.Plugin != "" {
			return nil, fmt.Errorf("ss plugin %q needs sing-box; native fallback cannot run it", pluginName(l.Plugin))
		}
		if _, ok := ssMethodKeyLen[l.Method]; !ok {
			return nil, fmt.Errorf("ss method %q is not in the native fallback set (aes-128-gcm / aes-256-gcm / chacha20-ietf-poly1305); it needs sing-box", l.Method)
		}
		return &ssNativeDialer{link: l}, nil
	case "socks5", "socks":
		u, err := url.Parse(link)
		if err != nil {
			return nil, fmt.Errorf("socks link: %w", err)
		}
		addr := u.Host
		if u.Port() == "" {
			addr = net.JoinHostPort(u.Hostname(), "1080")
		}
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		d, err := proxy.SOCKS5("tcp", addr, auth, &net.Dialer{Timeout: 15 * time.Second})
		if err != nil {
			return nil, err
		}
		return &socksDialer{kind: ExitSingBox, proxy: d}, nil
	default:
		return nil, fmt.Errorf("protocol %q needs sing-box; native fallback only covers ss/socks links", scheme)
	}
}

func pluginName(plugin string) string {
	name, _, _ := strings.Cut(plugin, ";")
	return name
}

// --- Shadowsocks AEAD (classic methods) --------------------------------

func ssMasterKey(password string, keyLen int) []byte {
	var out, prev []byte
	pw := []byte(password)
	for len(out) < keyLen {
		h := md5.New()
		h.Write(prev)
		h.Write(pw)
		prev = h.Sum(nil)
		out = append(out, prev...)
	}
	return out[:keyLen]
}

func ssSubkey(master, salt []byte, keyLen int) ([]byte, error) {
	r := hkdf.New(sha1.New, master, salt, []byte("ss-subkey"))
	key := make([]byte, keyLen)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, err
	}
	return key, nil
}

func ssAEAD(method string, key []byte) (cipher.AEAD, error) {
	switch method {
	case "aes-128-gcm", "aes-256-gcm":
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		return cipher.NewGCM(block)
	case "chacha20-ietf-poly1305":
		return chacha20poly1305.New(key)
	}
	return nil, fmt.Errorf("unsupported ss method %q", method)
}

func ssTargetAddr(addr string) ([]byte, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("target addr %q: bad port", addr)
	}
	var out []byte
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			out = append(out, 0x01)
			out = append(out, v4...)
		} else {
			out = append(out, 0x04)
			out = append(out, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return nil, fmt.Errorf("target host too long")
		}
		out = append(out, 0x03, byte(len(host)))
		out = append(out, host...)
	}
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(port))
	return append(out, pb[:]...), nil
}

type ssNativeDialer struct {
	link ssLink
}

func (d *ssNativeDialer) Kind() string { return ExitSingBox }

func (d *ssNativeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("shadowsocks exit is TCP-only, got %q", network)
	}
	target, err := ssTargetAddr(addr)
	if err != nil {
		return nil, err
	}
	keyLen := ssMethodKeyLen[d.link.Method]
	nd := net.Dialer{Timeout: 15 * time.Second}
	raw, err := nd.DialContext(ctx, "tcp", net.JoinHostPort(d.link.Host, strconv.Itoa(d.link.Port)))
	if err != nil {
		return nil, err
	}
	salt := make([]byte, keyLen)
	if _, err := rand.Read(salt); err != nil {
		raw.Close()
		return nil, err
	}
	sub, err := ssSubkey(ssMasterKey(d.link.Password, keyLen), salt, keyLen)
	if err != nil {
		raw.Close()
		return nil, err
	}
	aead, err := ssAEAD(d.link.Method, sub)
	if err != nil {
		raw.Close()
		return nil, err
	}
	c := &ssConn{Conn: raw, waead: aead, keyLen: keyLen, password: d.link.Password, method: d.link.Method}
	if _, err := raw.Write(salt); err != nil {
		raw.Close()
		return nil, err
	}
	if _, err := c.Write(target); err != nil {
		raw.Close()
		return nil, err
	}
	return c, nil
}

// ssConn is an AEAD-framed Shadowsocks stream. Wire format per chunk:
// [AEAD(2-byte BE length)][AEAD(payload)], nonce = little-endian
// counter starting at 0, +1 per AEAD operation. Payload ≤ 0x3FFF.
type ssConn struct {
	net.Conn
	waead    cipher.AEAD // client→server (client salt), set at dial time
	raead    cipher.AEAD // server→client (server salt), set on first read
	keyLen   int
	password string
	method   string

	wmu    sync.Mutex
	wnonce []byte
	rmu    sync.Mutex
	rnonce []byte
	rbuf   []byte
	saltIn bool
}

func incNonce(n []byte) {
	for i := range n {
		n[i]++
		if n[i] != 0 {
			break
		}
	}
}

func (c *ssConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.wnonce == nil {
		c.wnonce = make([]byte, c.waead.NonceSize())
	}
	total := 0
	for len(p) > 0 {
		n := len(p)
		if n > 0x3FFF {
			n = 0x3FFF
		}
		var lb [2]byte
		binary.BigEndian.PutUint16(lb[:], uint16(n))
		sealedLen := c.waead.Seal(nil, c.wnonce, lb[:], nil)
		incNonce(c.wnonce)
		sealedPayload := c.waead.Seal(nil, c.wnonce, p[:n], nil)
		incNonce(c.wnonce)
		if _, err := c.Conn.Write(append(sealedLen, sealedPayload...)); err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

func (c *ssConn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	for len(c.rbuf) == 0 {
		if err := c.readChunkLocked(); err != nil {
			return 0, err
		}
	}
	n := copy(p, c.rbuf)
	c.rbuf = c.rbuf[n:]
	return n, nil
}

func (c *ssConn) readChunkLocked() error {
	if c.rnonce == nil {
		c.rnonce = make([]byte, c.waead.NonceSize())
	}
	if !c.saltIn {
		salt := make([]byte, c.keyLen)
		if _, err := io.ReadFull(c.Conn, salt); err != nil {
			return err
		}
		sub, err := ssSubkey(ssMasterKey(c.password, c.keyLen), salt, c.keyLen)
		if err != nil {
			return err
		}
		aead, err := ssAEAD(c.method, sub)
		if err != nil {
			return err
		}
		c.raead = aead
		c.saltIn = true
	}
	tag := c.raead.Overhead()
	sealedLen := make([]byte, 2+tag)
	if _, err := io.ReadFull(c.Conn, sealedLen); err != nil {
		return err
	}
	lb, err := c.raead.Open(nil, c.rnonce, sealedLen, nil)
	if err != nil {
		return fmt.Errorf("ss: length chunk open: %w", err)
	}
	incNonce(c.rnonce)
	n := int(binary.BigEndian.Uint16(lb))
	if n > 0x3FFF {
		return fmt.Errorf("ss: chunk length %d out of range", n)
	}
	sealed := make([]byte, n+tag)
	if _, err := io.ReadFull(c.Conn, sealed); err != nil {
		return err
	}
	plain, err := c.raead.Open(nil, c.rnonce, sealed, nil)
	if err != nil {
		return fmt.Errorf("ss: payload chunk open: %w", err)
	}
	incNonce(c.rnonce)
	c.rbuf = plain
	return nil
}
