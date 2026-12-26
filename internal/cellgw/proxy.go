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

// takeoverListener gives the takeover Accept loop the same
// transient-error armour the DoT listener got in v0.25.8. Before
// v0.25.10, ANY Accept error — including ECONNABORTED from a queued
// connection the phone reset while switching networks — propagated
// out of ListenAndServe, and Service.Run treats that as fatal: the
// whole child (DoT included) died and restarted, counters zeroed.
// Transient errors are swallowed here with the shared capped
// backoff; only genuinely fatal ones (listener closed, bad fd)
// reach the caller.
type takeoverListener struct {
	net.Listener
	backoff time.Duration
}

func (l *takeoverListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err == nil {
			l.backoff = 0
			return conn, nil
		}
		if !isTransientAcceptError(err) {
			return nil, err
		}
		if l.backoff == 0 {
			l.backoff = dotAcceptBackoffMin
		} else if l.backoff *= 2; l.backoff > dotAcceptBackoffMax {
			l.backoff = dotAcceptBackoffMax
		}
		time.Sleep(l.backoff)
	}
}

// ListenAndServe binds the takeover address and serves until ctx ends.
func (p *Proxy) ListenAndServe(ctx context.Context) error {
	rawLn, err := net.Listen("tcp", p.cfg.TakeoverAddr)
	if err != nil {
		return fmt.Errorf("takeover listen %s: %w", p.cfg.TakeoverAddr, err)
	}
	ln := &takeoverListener{Listener: rawLn}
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
				p.engine.Counters.TakeoverArrived.Add(1)
				reason := fmt.Sprintf("接管连接总数已达上限 %d，拒绝来源 %v", cap(p.sem), conn.RemoteAddr())
				p.engine.Counters.noteTakeoverRefusedLimit(reason)
				p.engine.Events().Add("%s", reason)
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
	// v0.25.10: every connection that reaches handle() is counted as
	// ARRIVED first; each refusal below then bumps exactly one gate
	// counter with its reason, so arrived = successes + gate deaths
	// and the panel can name the gate. Before this, only the success
	// at the bottom was counted and every death was a log line.
	p.engine.Counters.TakeoverArrived.Add(1)
	srcIP := remoteIP(client.RemoteAddr())
	// Source whitelist re-check inside the proxy (audit M5). nftables
	// is supposed to keep strangers from ever reaching this listener,
	// but the proxy does not trust that: if the rules are missing or
	// the takeover address was reconfigured to a public interface, a
	// stranger must still be refused here, with the same list the DNS
	// side enforces.
	if !p.engine.AllowedSource(srcIP) {
		log.Printf("cellgw: takeover from %v refused: source not whitelisted", srcIP)
		reason := fmt.Sprintf("来源 %v 不在白名单内", srcIP)
		p.engine.Counters.noteTakeoverRefusedSource(reason)
		p.engine.Events().Add("接管拒绝（白名单）：%s", reason)
		return
	}
	if !p.acquireSource(srcIP) {
		log.Printf("cellgw: takeover from %v refused: per-source connection limit (%d)", srcIP, p.maxPer)
		reason := fmt.Sprintf("来源 %v 超过单源接管连接上限 %d", srcIP, p.maxPer)
		p.engine.Counters.noteTakeoverRefusedLimit(reason)
		p.engine.Events().Add("接管拒绝（连接上限）：%s", reason)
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
		reason := fmt.Sprintf("来源 %v：取原始目标端口失败：%v", srcIP, err)
		p.engine.Counters.noteTakeoverNoTarget(reason)
		p.engine.Events().Add("接管拒绝（无目标）：%s", reason)
		return
	}
	sniffed, sniffErr := SniffConnection(client)
	var conn net.Conn
	target := ""
	if sniffErr == nil {
		conn = sniffed.Conn
		target = sniffed.SNI
		if target == "" {
			target = sniffed.Host
		}
	}
	if target == "" {
		// No SNI/Host — or no sniff at all. The association cache is
		// the fallback for both (design §3; only a unique fresh hit is
		// trustworthy). The sniff-ERROR case matters as much as the
		// empty case (v0.25.10): server-speaks-first protocols (IMAP
		// 993, POP3 995, SMTP submission) never send the first byte,
		// so sniffing can only block until its timeout — before this
		// fix those connections died after 10s even when the cache
		// knew exactly where they belonged, contradicting the
		// takeover's "non-443 ports work unchanged" contract. Any
		// bytes the sniffer did consume replay through sniffed.Conn,
		// so rescuing mid-stream loses nothing.
		if dom, unique := p.engine.Assoc().Lookup(srcIP); unique {
			target = dom
			if sniffed != nil {
				conn = sniffed.Conn
			}
		}
	}
	if target == "" {
		if sniffErr != nil {
			log.Printf("cellgw: takeover from %v: %v", srcIP, sniffErr)
			reason := fmt.Sprintf("来源 %v 端口 %d：嗅探连接失败：%v", srcIP, dstPort, sniffErr)
			p.engine.Counters.noteTakeoverNoTarget(reason)
			p.engine.Events().Add("接管拒绝（无目标）：%s", reason)
			return
		}
		log.Printf("cellgw: takeover from %v port %d: no recoverable target, refusing", srcIP, dstPort)
		reason := fmt.Sprintf("来源 %v 端口 %d：无 SNI/Host，且近期查询记录无唯一命中，猜不出目标", srcIP, dstPort)
		p.engine.Counters.noteTakeoverNoTarget(reason)
		p.engine.Events().Add("接管拒绝（无目标）：%s", reason)
		return
	}
	if conn == nil {
		conn = client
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
		reason := fmt.Sprintf("目标 %s（来源 %v）：%v", target, srcIP, err)
		p.engine.Counters.noteTakeoverNoTarget(reason)
		p.engine.Events().Add("接管拒绝（目标解析）：%s", reason)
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
		reason := fmt.Sprintf("目标 %s → %v 经 %s 出口拨号失败：%v", target, ips, p.exits().Kind(), dialErr)
		p.engine.Counters.noteTakeoverDialFail(reason)
		p.engine.Events().Add("接管拨号失败：%s", reason)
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

// relayDrainGrace bounds how long relayCounted waits for the second
// direction after the first one ends. A peer that half-closes
// (CloseWrite after its request, then reads the response — HTTP/1.0
// style clients, several SDKs) needs the surviving direction to
// drain; a peer that simply vanishes must not pin the slot forever.
const relayDrainGrace = 30 * time.Second

// relayCounted copies both directions and adds the byte total to
// counter. It returns when BOTH directions are done — before
// v0.25.10 it returned on the FIRST direction's end, and handle's
// deferred closes then truncated whatever the other direction still
// had in flight: a half-closing client lost the tail of its own
// response, deterministically, regardless of network quality.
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
	select {
	case <-done:
	case <-time.After(relayDrainGrace):
	}
}
