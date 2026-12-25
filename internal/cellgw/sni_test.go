package cellgw

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// captureClientHello runs a real TLS client handshake into a buffer and
// returns the raw first TLS record(s) the client sent. The handshake is
// driven in a goroutine: with no server it blocks after sending the
// ClientHello, which is exactly the bytes we want.
func captureClientHello(t *testing.T, serverName string) []byte {
	t.Helper()
	c1, c2 := net.Pipe()
	var mu sync.Mutex
	var buf bytes.Buffer
	go func() {
		tmp := make([]byte, 4096)
		for {
			n, err := c2.Read(tmp)
			if n > 0 {
				mu.Lock()
				buf.Write(tmp[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	cli := tls.Client(c1, &tls.Config{ServerName: serverName, InsecureSkipVerify: true}) //nolint:gosec // test capture only
	go func() { _ = cli.Handshake() }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := buf.Len()
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("captured no ClientHello bytes")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Let the full record land, then snapshot.
	time.Sleep(50 * time.Millisecond)
	_ = c1.Close()
	_ = c2.Close()
	mu.Lock()
	defer mu.Unlock()
	out := append([]byte(nil), buf.Bytes()...)
	if len(out) == 0 {
		t.Fatal("captured no ClientHello bytes")
	}
	return out
}

// splitHelloRecords re-frames a captured ClientHello so the handshake
// message spans two TLS records — the fragmentation case from design §3.
func splitHelloRecords(t *testing.T, raw []byte) []byte {
	t.Helper()
	if len(raw) < 6 || raw[0] != 22 {
		t.Fatalf("capture does not start with a handshake record: % x", raw[:6])
	}
	recLen := int(binary.BigEndian.Uint16(raw[3:5]))
	body := raw[5 : 5+recLen]
	if len(body) < 100 {
		t.Fatalf("hello body suspiciously small: %d", len(body))
	}
	half := len(body) / 2
	var out bytes.Buffer
	for _, part := range [][]byte{body[:half], body[half:]} {
		out.WriteByte(22)
		out.Write(raw[1:3]) // version
		var lb [2]byte
		binary.BigEndian.PutUint16(lb[:], uint16(len(part)))
		out.Write(lb[:])
		out.Write(part)
	}
	return out.Bytes()
}

func TestSniffSNIFromRealClientHello(t *testing.T) {
	raw := captureClientHello(t, "example.test")
	res, err := sniffBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsTLS || res.SNI != "example.test" {
		t.Fatalf("got %+v, want SNI example.test", res)
	}
	// The buffered conn must replay the exact hello bytes.
	replayed := make([]byte, len(raw))
	if _, err := io.ReadFull(res.Conn, replayed); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !bytes.Equal(replayed, raw) {
		t.Fatal("replayed bytes differ from the original ClientHello")
	}
}

func TestSniffSNIFragmentedAcrossRecords(t *testing.T) {
	raw := captureClientHello(t, "frag.example.test")
	frag := splitHelloRecords(t, raw)
	res, err := sniffBytes(frag)
	if err != nil {
		t.Fatal(err)
	}
	if res.SNI != "frag.example.test" {
		t.Fatalf("fragmented hello: got SNI %q", res.SNI)
	}
}

func TestSniffSNIByteByByte(t *testing.T) {
	raw := captureClientHello(t, "drip.example.test")
	c1, c2 := net.Pipe()
	go func() {
		for _, b := range raw {
			_, _ = c1.Write([]byte{b})
		}
	}()
	res, err := SniffConnection(c2)
	if err != nil {
		t.Fatal(err)
	}
	if res.SNI != "drip.example.test" {
		t.Fatalf("byte-by-byte hello: got SNI %q", res.SNI)
	}
	_ = c1.Close()
	_ = c2.Close()
}

func TestSniffNoSNI(t *testing.T) {
	raw := captureClientHello(t, "")
	res, err := sniffBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if res.SNI != "" {
		t.Fatalf("expected empty SNI, got %q", res.SNI)
	}
}

func TestSniffHTTPHost(t *testing.T) {
	req := "GET http://plain.example.test/path HTTP/1.1\r\nHost: plain.example.test:8080\r\nUser-Agent: test\r\n\r\n"
	res, err := sniffBytes([]byte(req))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsTLS || res.Host != "plain.example.test" {
		t.Fatalf("got %+v, want host plain.example.test", res)
	}
}

// sniffBytes feeds raw bytes through a pipe into SniffConnection.
func sniffBytes(raw []byte) (*SniffResult, error) {
	c1, c2 := net.Pipe()
	go func() {
		_, _ = c1.Write(raw)
	}()
	res, err := SniffConnection(c2)
	if err != nil {
		_ = c1.Close()
		_ = c2.Close()
		return nil, err
	}
	// Wrap: reads on res.Conn after sniffing must not block on the pipe
	// writer; caller closes.
	defer func() { _ = c1.Close() }()
	return res, nil
}
