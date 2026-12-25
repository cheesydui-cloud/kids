package cellgw

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync"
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

	// Concurrency guards (audit L1): sem caps total in-flight takeover
	// connections; srcCount caps them per client IP.
	sem      chan struct{}
	srcMu    sync.Mutex
	srcCount map[string]int
	maxPer   int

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
	return &Proxy{
		cfg:       cfg,
		engine:    engine,
		exits:     exits,
		profileOf: ProfileOf,
		sem:       make(chan struct{}, cfg.MaxTakeoverConns),
		srcCount:  map[string]int{},
		maxPer:    cfg.MaxConnsPerSource,
	}
}

// acquireSource/releaseSource track per-source in-flight connections.
func (p *Proxy) acquireSource(ip net.IP) bool {
	if ip == nil || p.maxPer <= 0 {
		return true
	}
	key := ip.String()
	p.srcMu.Lock()
	defer p.srcMu.Unlock()
	if p.srcCount[key] >= p.maxPer {
		return false
	}
	p.srcCount[key]++
	return true
}

func (p *Proxy) releaseSource(ip net.IP) {
	if ip == nil || p.maxPer <= 0 {
		return
	}
	key := ip.String()
	p.srcMu.Lock()
	defer p.srcMu.Unlock()
	if n := p.srcCount[key]; n <= 1 {
		delete(p.srcCount, key)
	} else {
		p.srcCount[key] = n - 1
	}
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
		// Global concurrency cap (audit L1): refuse fast when full
		// rather than piling up goroutines behind 10s sniff windows.
		if p.sem != nil {
			select {
			case p.sem <- struct{}{}:
			default:
				log.Printf("cellgw: takeover connection limit (%d) reached, refusing %v", cap(p.sem), conn.RemoteAddr())
				_ = conn.Close()
				continue
			}
		}
		go func(c net.Conn) {
			if p.sem != nil {
				defer func() { <-p.sem }()
			}
			p.handle(c)
		}(conn)
	}
}

func (p *Proxy) handle(client net.Conn) {
	defer client.Close()
	srcIP := remoteIP(client.RemoteAddr())
	// Source whitelist re-check inside the proxy (audit M5). nftables
	// is supposed to keep strangers from ever reaching this listener,
	// but the proxy does not trust that: if the rules are missing or
	// the takeover address was reconfigured to a public interface, a
	// stranger must still be refused here, with the same list the DNS
	// side enforces.
	if !p.engine.AllowedSource(srcIP) {
		log.Printf("cellgw: takeover from %v refused: source not whitelisted", srcIP)
		return
	}
	if !p.acquireSource(srcIP) {
		log.Printf("cellgw: takeover from %v refused: per-source connection limit (%d)", srcIP, p.maxPer)
		return
	}
	defer p.releaseSource(srcIP)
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
	// Resolve once, validate the address set, then dial BY IP (audit
	// M3). The old flow validated one resolution and then dialed by
	// name, letting the dialer re-resolve through a different resolver
	// at a different time — a DNS-rebinding TOCTOU: the checked answer
	// could be public while the dialed answer was the node's own LAN.
	// Dialing the validated IPs closes the gap; SNI/Host ride inside
	// the relayed byte stream, so the target site is unaffected. SOCKS
	// exits receive the IP as the target address for the same reason.
	ips, err := ResolveDialTarget(ctx, p.engine, target)
	if err != nil {
		log.Printf("cellgw: takeover to %q refused: %v", target, err)
		return
	}
	var upstream net.Conn
	var dialErr error
	for _, ip := range ips {
		addr := net.JoinHostPort(ip.String(), strconv.Itoa(dstPort))
		upstream, dialErr = p.exits().DialContext(ctx, "tcp", addr)
		if dialErr == nil {
			break
		}
	}
	if upstream == nil {
		log.Printf("cellgw: takeover dial %s (%v) via %s: %v", target, ips, p.exits().Kind(), dialErr)
		return
	}
	defer upstream.Close()
	p.engine.Counters.TakeoverConns.Add(1)
	relayCounted(conn, upstream, &p.engine.Counters.TakeoverBytes)
}

// ResolveDialTarget resolves a target ONCE and returns exactly the
// addresses the proxy may dial: the public subset of the resolution,
// with blocked ranges (loopback/private/link-local/metadata — design
// §3) filtered out. It errors when the name does not resolve or when
// every address is blocked. Callers must dial these IPs, never
// re-resolve the name (audit M3: validation and dialing must consume
// the same resolution, or DNS rebinding slips between them).
func ResolveDialTarget(ctx context.Context, e *Engine, target string) ([]net.IP, error) {
	if ip := net.ParseIP(target); ip != nil {
		if IsBlockedTargetIP(ip) {
			return nil, fmt.Errorf("target ip %s is in a blocked range", target)
		}
		return []net.IP{ip}, nil
	}
	ips, err := e.ResolveReal(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", target, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve %s: no A records", target)
	}
	pub := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if !IsBlockedTargetIP(ip) {
			pub = append(pub, ip)
		}
	}
	if len(pub) == 0 {
		return nil, fmt.Errorf("all addresses of %s are in blocked ranges", target)
	}
	return pub, nil
}

// ValidateTarget reports whether target may be dialed at all. Kept as
// the boolean front door to ResolveDialTarget; the proxy itself uses
// ResolveDialTarget so the dial consumes the validated addresses.
func ValidateTarget(ctx context.Context, e *Engine, target string) error {
	_, err := ResolveDialTarget(ctx, e, target)
	return err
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
