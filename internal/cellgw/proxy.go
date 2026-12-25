package cellgw

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync/atomic"
	"time"
)

// Proxy is the takeover listener. nftables REDIRECT lands every TCP
// connection from a whitelisted source that was addressed to the
// gateway's own IP here; the proxy recovers the intended target and
// relays the stream through the active exit.
//
// The original destination port is recovered from the socket via
// SO_ORIGINAL_DST (REDIRECT preserves it there), so non-443/80 services
// (8443, 5222, 993, ...) work unchanged (design §3).
type Proxy struct {
	cfg    ProfileConfig
	engine *Engine
	// exits resolves the currently-active exit (the prober may have
	// fallen back to direct). It is consulted per connection.
	exits func() ExitDialer
	// profileOf attributes a connection to a profile (design §8 seam).
	profileOf func(ConnInfo) string
	// originalPort recovers the pre-REDIRECT destination port; tests
	// substitute it (no NAT on a developer machine).
	originalPort func(net.Conn) (int, error)

	ln net.Listener
}

// ConnInfo is what profileOf sees about a connection.
type ConnInfo struct {
	SrcIP   net.IP
	DstPort int
	Target  string // recovered domain, "" when unknown
}

// ProfileOf is the attribution seam from design §8: it maps a taken-over
// connection to its profile. Phase 1 has exactly one profile and always
// returns it; a future multi-user phase swaps the implementation
// (dedicated IP / association attribution) without touching callers.
func ProfileOf(info ConnInfo) string { return "default" }

func NewProxy(cfg ProfileConfig, engine *Engine, exits func() ExitDialer) *Proxy {
	cfg.withDefaults()
	return &Proxy{cfg: cfg, engine: engine, exits: exits, profileOf: ProfileOf}
}

// ListenAndServe binds the takeover address and serves until ctx ends.
func (p *Proxy) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", p.cfg.TakeoverAddr)
	if err != nil {
		return fmt.Errorf("takeover listen %s: %w", p.cfg.TakeoverAddr, err)
	}
	p.ln = ln
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("takeover accept: %w", err)
		}
		go p.handle(conn)
	}
}

func (p *Proxy) handle(client net.Conn) {
	defer client.Close()
	srcIP := remoteIP(client.RemoteAddr())
	portFn := p.originalPort
	if portFn == nil {
		portFn = originalDstPort
	}
	dstPort, err := portFn(client)
	if err != nil {
		log.Printf("cellgw: takeover from %v: original dst: %v", srcIP, err)
		return
	}
	sniffed, err := SniffConnection(client)
	if err != nil {
		log.Printf("cellgw: takeover from %v: %v", srcIP, err)
		return
	}
	conn := sniffed.Conn

	target := sniffed.SNI
	if target == "" {
		target = sniffed.Host
	}
	if target == "" {
		// No SNI/Host: fall back to the association cache. Only a
		// unique fresh hit is trustworthy (design §3).
		if dom, unique := p.engine.Assoc().Lookup(srcIP); unique {
			target = dom
		}
	}
	if target == "" {
		log.Printf("cellgw: takeover from %v port %d: no recoverable target, refusing", srcIP, dstPort)
		return
	}
	_ = p.profileOf(ConnInfo{SrcIP: srcIP, DstPort: dstPort, Target: target})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := ValidateTarget(ctx, p.engine, target); err != nil {
		log.Printf("cellgw: takeover to %q refused: %v", target, err)
		return
	}
	addr := net.JoinHostPort(target, strconv.Itoa(dstPort))
	upstream, err := p.exits().DialContext(ctx, "tcp", addr)
	if err != nil {
		log.Printf("cellgw: takeover dial %s via %s: %v", addr, p.exits().Kind(), err)
		return
	}
	defer upstream.Close()
	p.engine.Counters.TakeoverConns.Add(1)
	relayCounted(conn, upstream, &p.engine.Counters.TakeoverBytes)
}

// ValidateTarget resolves a target domain and refuses it when every
// resolved address is blocked (loopback/private/link-local/metadata —
// design §3), or when the name does not resolve at all. If at least one
// public address exists the dial proceeds by name and the dialer's own
// resolution decides; the check exists to stop the gateway being used
// as a springboard into the node's own networks.
func ValidateTarget(ctx context.Context, e *Engine, target string) error {
	if ip := net.ParseIP(target); ip != nil {
		if IsBlockedTargetIP(ip) {
			return fmt.Errorf("target ip %s is in a blocked range", target)
		}
		return nil
	}
	ips, err := e.ResolveReal(ctx, target)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", target, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("resolve %s: no A records", target)
	}
	for _, ip := range ips {
		if !IsBlockedTargetIP(ip) {
			return nil
		}
	}
	return fmt.Errorf("all addresses of %s are in blocked ranges", target)
}

// relayCounted copies both directions until either side ends, adding
// the byte total to counter.
func relayCounted(a, b net.Conn, counter *atomic.Uint64) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		n, _ := io.Copy(dst, src)
		counter.Add(uint64(n))
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
}
