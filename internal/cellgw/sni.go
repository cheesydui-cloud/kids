package cellgw

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// This file recovers the intended target of a taken-over connection.
//
// The hard part is the TLS ClientHello: it may be split across several
// TCP segments and even across several TLS records (large hellos with
// many extensions / key shares). Reading only the first packet — the
// classic bug in hand-rolled SNI proxies — silently drops the SNI on
// exactly the modern clients that matter. ReadClientHello therefore
// accumulates whole TLS records until the handshake message is complete
// (bounded by a deadline and a size cap), then parses. Everything read
// is returned so the caller can replay it verbatim to the target: the
// proxy never terminates TLS.

const (
	maxHelloBytes = 64 * 1024 // cap for the accumulated ClientHello
	helloTimeout  = 10 * time.Second
)

// PeekedConn wraps a connection whose first bytes were already consumed
// by sniffing; reads drain the recorded prefix first, then the socket.
// The prefix is recorded at the socket boundary (a TeeReader under the
// sniffing bufio), so it contains every byte the sniffer pulled —
// including bufio read-ahead — in order, with nothing lost or doubled.
type PeekedConn struct {
	net.Conn
	r io.Reader
}

func (c *PeekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// SniffResult is what sniffing learned about a connection.
type SniffResult struct {
	// SNI is the TLS server_name (empty for plain HTTP / no SNI).
	SNI string
	// Host is the HTTP Host header (plain-HTTP connections only).
	Host string
	// IsTLS distinguishes a TLS ClientHello from plain HTTP.
	IsTLS bool
	// Conn replays the consumed prefix, then the socket.
	Conn net.Conn
}

// SniffConnection reads the first flight of a connection and classifies
// it. The returned SniffResult.Conn must be used for the session (it
// carries the buffered bytes). On error the result is still returned
// (never nil): its Conn replays the recorded prefix, so a caller that
// can name the target another way may still relay the stream.
func SniffConnection(conn net.Conn) (*SniffResult, error) {
	_ = conn.SetReadDeadline(time.Now().Add(helloTimeout))
	defer conn.SetReadDeadline(time.Time{})
	var recorded bytes.Buffer
	br := bufio.NewReaderSize(io.TeeReader(conn, &recorded), 8192)
	res := &SniffResult{}
	defer func() {
		res.Conn = &PeekedConn{Conn: conn, r: io.MultiReader(bytes.NewReader(recorded.Bytes()), conn)}
	}()

	// Error returns carry the partial result too (v0.25.10): res.Conn
	// replays whatever prefix was recorded, so the caller can still
	// relay the connection when it can name a target another way
	// (the association cache) — e.g. server-speaks-first protocols
	// whose only "error" is that the client never speaks first.
	first, err := br.Peek(1)
	if err != nil {
		return res, fmt.Errorf("sniff: read first byte: %w", err)
	}
	// TLS records start with content type 22 (handshake).
	if first[0] == 22 {
		res.IsTLS = true
		hello, err := readClientHello(br)
		if err != nil {
			return res, err
		}
		sni, err := parseClientHelloSNI(hello)
		if err != nil {
			return res, err
		}
		res.SNI = sni
		return res, nil
	}
	// Not TLS: only plain HTTP is worth parsing. If the first bytes
	// cannot be the start of any HTTP method, bail out immediately
	// (audit D8) — the pre-fix code fed every client-speaks-first
	// binary protocol to the HTTP reader, which waited for a blank
	// line / 32KB / the sniff deadline before giving up, parking a
	// takeover slot the whole time.
	if !looksLikeHTTPStart(br) {
		return res, errors.New("sniff: not TLS or HTTP")
	}
	// Plain HTTP: read until end of headers, extract Host.
	host, err := readHTTPHost(br)
	if err != nil {
		return res, err
	}
	res.Host = host
	return res, nil
}

// readClientHello accumulates TLS records from br until one complete
// ClientHello handshake message has been read, and returns the
// handshake message bytes (starting with the handshake type byte).
// Records are consumed from br — the PeekedConn replays them because br
// is the same buffered reader.
func readClientHello(br *bufio.Reader) ([]byte, error) {
	var handshake []byte
	for {
		hdr := make([]byte, 5)
		if _, err := io.ReadFull(br, hdr); err != nil {
			return nil, fmt.Errorf("sniff: read tls record header: %w", err)
		}
		if hdr[0] != 22 {
			return nil, errors.New("sniff: first tls record is not a handshake")
		}
		recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
		if recLen <= 0 || recLen > 18432 {
			return nil, fmt.Errorf("sniff: implausible tls record length %d", recLen)
		}
		if len(handshake)+recLen > maxHelloBytes {
			return nil, errors.New("sniff: clienthello exceeds size cap")
		}
		rec := make([]byte, recLen)
		if _, err := io.ReadFull(br, rec); err != nil {
			return nil, fmt.Errorf("sniff: read tls record body: %w", err)
		}
		handshake = append(handshake, rec...)
		if len(handshake) >= 4 {
			hsLen := int(handshake[1])<<16 | int(handshake[2])<<8 | int(handshake[3])
			if handshake[0] != 1 {
				return nil, fmt.Errorf("sniff: handshake type %d is not client_hello", handshake[0])
			}
			if len(handshake)-4 >= hsLen {
				return handshake[:4+hsLen], nil
			}
		}
		// else: hello spans more records — keep accumulating.
	}
}

// parseClientHelloSNI extracts server_name from a complete ClientHello
// handshake message. Returns "" (not an error) when the client sent no
// SNI — the caller then falls back to the association cache.
func parseClientHelloSNI(hs []byte) (string, error) {
	// handshake: type(1) len(3) version(2) random(32) session_id(1+)
	p := 4
	if len(hs) < p+34 {
		return "", errors.New("sniff: clienthello too short")
	}
	p += 34
	if p >= len(hs) {
		return "", errors.New("sniff: clienthello truncated at session id")
	}
	sidLen := int(hs[p])
	p += 1 + sidLen
	if p+2 > len(hs) {
		return "", errors.New("sniff: clienthello truncated at cipher suites")
	}
	csLen := int(binary.BigEndian.Uint16(hs[p:]))
	p += 2 + csLen
	if p >= len(hs) {
		return "", errors.New("sniff: clienthello truncated at compression")
	}
	compLen := int(hs[p])
	p += 1 + compLen
	if p+2 > len(hs) {
		return "", nil // no extensions
	}
	extLen := int(binary.BigEndian.Uint16(hs[p:]))
	p += 2
	end := p + extLen
	if end > len(hs) {
		end = len(hs)
	}
	for p+4 <= end {
		extType := binary.BigEndian.Uint16(hs[p:])
		extBodyLen := int(binary.BigEndian.Uint16(hs[p+2:]))
		p += 4
		if p+extBodyLen > end {
			return "", errors.New("sniff: extension overruns clienthello")
		}
		body := hs[p : p+extBodyLen]
		p += extBodyLen
		if extType != 0 { // server_name
			continue
		}
		return parseServerNameList(body)
	}
	return "", nil
}

func parseServerNameList(body []byte) (string, error) {
	if len(body) < 2 {
		return "", errors.New("sniff: server_name list too short")
	}
	listLen := int(binary.BigEndian.Uint16(body))
	p := 2
	end := p + listLen
	if end > len(body) {
		end = len(body)
	}
	for p+3 <= end {
		nameType := body[p]
		nameLen := int(binary.BigEndian.Uint16(body[p+1:]))
		p += 3
		if p+nameLen > end {
			return "", errors.New("sniff: server_name entry overruns list")
		}
		if nameType == 0 { // host_name
			return strings.ToLower(string(body[p : p+nameLen])), nil
		}
		p += nameLen
	}
	return "", nil
}

// readHTTPHost reads an HTTP request head and returns the Host value
// (without port). It consumes only through the header terminator.
// The size cap is enforced WHILE reading (v0.25.10): the old
// ReadString version only checked after a full line had been
// accumulated, so a newline-less flood could grow memory without
// bound until the sniff deadline — on a 512MB node that is a real
// hazard from a single connection. ReadSlice fragments keep every
// step under the cap.
var httpMethods = []string{"GET ", "POST", "HEAD", "PUT ", "DELETE", "OPTIONS", "PATCH", "CONNECT", "TRACE"}

// looksLikeHTTPStart reports whether the buffered prefix could still
// grow into one of the HTTP methods. A short peek that errors (peer
// sent less) is judged on the bytes that did arrive.
func looksLikeHTTPStart(br *bufio.Reader) bool {
	b, _ := br.Peek(8)
	if len(b) == 0 {
		return false
	}
	cand := strings.ToUpper(string(b))
	for _, m := range httpMethods {
		if strings.HasPrefix(m, cand) || strings.HasPrefix(cand, m) {
			return true
		}
	}
	return false
}

func readHTTPHost(br *bufio.Reader) (string, error) {
	var head, lineBuf bytes.Buffer
	for {
		frag, err := br.ReadSlice('\n')
		head.Write(frag)
		lineBuf.Write(frag)
		if head.Len() > 32*1024 {
			return "", errors.New("sniff: http head exceeds size cap")
		}
		if err == bufio.ErrBufferFull {
			continue // same line continues in the next fragment
		}
		if err != nil {
			return "", fmt.Errorf("sniff: read http head: %w", err)
		}
		trimmed := strings.TrimRight(lineBuf.String(), "\r\n")
		lineBuf.Reset()
		if trimmed == "" {
			break // end of headers
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "host:") {
			host := strings.TrimSpace(trimmed[len("host:"):])
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			return strings.ToLower(host), nil
		}
	}
	return "", nil // header block with no Host (HTTP/1.0) — caller decides
}
