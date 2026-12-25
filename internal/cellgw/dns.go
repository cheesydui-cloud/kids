package cellgw

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
)

// RuleSets bundles the domain/IP snapshots the engine decides with. Any
// set may be nil (treated as empty) so a missing snapshot degrades to
// "everything unlisted goes through the geoip check / gateway" rather
// than failing to start.
type RuleSets struct {
	GeositeCN *DomainSet // domestic domains → direct
	Ads       *DomainSet // ad domains → NXDOMAIN (when enabled)
	GeoIPCN   *CIDRSet   // domestic IPs for the second-stage check
	Version   string
}

// Counters are the display-only statistics the panel shows (design §7:
// never billed, never per-domain).
type Counters struct {
	Queries        atomic.Uint64
	DirectAnswers  atomic.Uint64
	GatewayAnswers atomic.Uint64
	AdsBlocked     atomic.Uint64
	Refused        atomic.Uint64 // non-whitelisted sources
	TakeoverConns  atomic.Uint64
	TakeoverBytes  atomic.Uint64
}

type CountersSnapshot struct {
	Queries        uint64 `json:"queries"`
	DirectAnswers  uint64 `json:"direct_answers"`
	GatewayAnswers uint64 `json:"gateway_answers"`
	AdsBlocked     uint64 `json:"ads_blocked"`
	Refused        uint64 `json:"refused"`
	TakeoverConns  uint64 `json:"takeover_conns"`
	TakeoverBytes  uint64 `json:"takeover_bytes"`
}

func (c *Counters) Snapshot() CountersSnapshot {
	return CountersSnapshot{
		Queries:        c.Queries.Load(),
		DirectAnswers:  c.DirectAnswers.Load(),
		GatewayAnswers: c.GatewayAnswers.Load(),
		AdsBlocked:     c.AdsBlocked.Load(),
		Refused:        c.Refused.Load(),
		TakeoverConns:  c.TakeoverConns.Load(),
		TakeoverBytes:  c.TakeoverBytes.Load(),
	}
}

// Engine is the split-horizon DNS brain. It is transport-agnostic:
// ServeDNS plugs into miekg/dns servers (DoT, plain UDP/TCP).
type Engine struct {
	cfg       ProfileConfig
	sets      RuleSets
	customDir *DomainSet
	customPrx *DomainSet
	whitelist *CIDRSet

	cn      Resolver // domestic DoH (ECS)
	foreign Resolver // foreign plain resolver

	answers *answerCache
	assoc   *assocCache

	Counters Counters

	obsMu     sync.Mutex
	observed  map[string]struct{} // client /24s seen (whitelist assistant)
	gatewayIP net.IP
}

// NewEngine wires an engine. cn/foreign may be nil to build them from
// the profile's configured upstreams.
func NewEngine(cfg ProfileConfig, sets RuleSets, cn, foreign Resolver) *Engine {
	cfg.withDefaults()
	if cn == nil {
		cn = NewDoHResolver(cfg.CNUpstreamDoH)
	}
	if foreign == nil {
		foreign = NewUDPResolver(cfg.ForeignUpstream)
	}
	e := &Engine{
		cfg:       cfg,
		sets:      sets,
		customDir: NewDomainSet(cfg.CustomDirect...),
		customPrx: NewDomainSet(cfg.CustomProxy...),
		whitelist: NewCIDRSet(cfg.ClientCIDRs...),
		cn:        cn,
		foreign:   foreign,
		answers:   newAnswerCache(4096),
		assoc:     newAssocCache(cfg.assocWindow(), 4096),
		observed:  map[string]struct{}{},
	}
	if cfg.GatewayIP != "" {
		e.gatewayIP = net.ParseIP(cfg.GatewayIP).To4()
	}
	return e
}

// Assoc exposes the association cache (the takeover proxy consults it).
func (e *Engine) Assoc() *assocCache { return e.assoc }

// ObservedSegments returns the client /24 networks seen so far, for the
// whitelist assistant (design §6).
func (e *Engine) ObservedSegments() []string {
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	out := make([]string, 0, len(e.observed))
	for s := range e.observed {
		out = append(out, s)
	}
	return out
}

func (e *Engine) noteObserved(src net.IP) {
	if ip4 := src.To4(); ip4 != nil {
		seg := ip4.Mask(net.CIDRMask(24, 32)).String() + "/24"
		e.obsMu.Lock()
		e.observed[seg] = struct{}{}
		e.obsMu.Unlock()
	}
}

// allowedSource enforces the whitelist (skipped in observe-only mode).
func (e *Engine) allowedSource(src net.IP) bool {
	if e.cfg.ObserveOnly {
		return true
	}
	return e.whitelist.Contains(src)
}

// Decide is the pure decision core for one A question, separated from
// the wire so tests can drive it without sockets. It returns the
// response message to send (already addressed as a reply to q).
func (e *Engine) Decide(ctx context.Context, q *dns.Msg, srcIP net.IP) *dns.Msg {
	e.Counters.Queries.Add(1)
	e.noteObserved(srcIP)
	resp := new(dns.Msg)
	resp.SetReply(q)
	resp.RecursionAvailable = true

	if len(q.Question) == 0 {
		resp.Rcode = dns.RcodeFormatError
		return resp
	}
	if !e.allowedSource(srcIP) {
		e.Counters.Refused.Add(1)
		resp.Rcode = dns.RcodeRefused
		return resp
	}

	question := q.Question[0]
	name := normalizeDomain(question.Name)
	qtype := question.Qtype

	// AAAA / HTTPS / SVCB: always NODATA — blocks IPv6 bypass and most
	// ECH config discovery (design §2).
	if qtype == dns.TypeAAAA || qtype == dns.TypeHTTPS || qtype == dns.TypeSVCB {
		return resp
	}
	// Anything that is not A passes through the foreign resolver as-is;
	// the takeover only rewrites A answers.
	if qtype != dns.TypeA {
		up, err := e.foreign.Exchange(ctx, q, nil)
		if err != nil || up == nil {
			resp.Rcode = dns.RcodeServerFailure
			return resp
		}
		up.Id = q.Id
		return up
	}

	// --- A records: the split-horizon decision order (design §2) ---
	// 1. custom proxy list wins over everything.
	if e.customPrx.Contains(name) {
		return e.gatewayAnswer(q, resp, srcIP, name)
	}
	// 2. custom direct list.
	if e.customDir.Contains(name) {
		return e.directAnswer(ctx, q, resp, srcIP)
	}
	// 3. ads → NXDOMAIN.
	if e.cfg.AdsBlock && e.sets.Ads.Contains(name) {
		e.Counters.AdsBlocked.Add(1)
		resp.Rcode = dns.RcodeNameError
		return resp
	}
	// 4. geosite CN → direct via domestic DoH + ECS.
	if e.sets.GeositeCN.Contains(name) {
		return e.directAnswer(ctx, q, resp, srcIP)
	}
	// 5. Unlisted: resolve via the foreign resolver, then geoip-check
	// the result; a domestic IP still goes direct (re-answered through
	// the domestic DoH so CDN localization uses the phone's area).
	if cached := e.answers.get(name, dns.TypeA); cached != nil {
		cached.Id = q.Id
		return cached
	}
	up, err := e.foreign.Exchange(ctx, q, nil)
	if err != nil || up == nil {
		resp.Rcode = dns.RcodeServerFailure
		return resp
	}
	ips := aRecords(up)
	isCN := false
	for _, ip := range ips {
		if e.sets.GeoIPCN.Contains(ip) {
			isCN = true
			break
		}
	}
	if isCN {
		return e.directAnswer(ctx, q, resp, srcIP)
	}
	if len(ips) == 0 {
		// NODATA/NXDOMAIN from upstream: pass it through untouched.
		up.Id = q.Id
		return up
	}
	// 6. Foreign: point at the gateway and remember the association.
	e.answers.put(name, dns.TypeA, up) // real answer cached for the proxy
	return e.gatewayAnswer(q, resp, srcIP, name)
}

// directAnswer resolves through the domestic DoH resolver with ECS set
// to the client's /24 (design §2).
func (e *Engine) directAnswer(ctx context.Context, q *dns.Msg, resp *dns.Msg, srcIP net.IP) *dns.Msg {
	e.Counters.DirectAnswers.Add(1)
	up, err := e.cn.Exchange(ctx, q, clientSubnetOf(srcIP))
	if err != nil || up == nil {
		resp.Rcode = dns.RcodeServerFailure
		return resp
	}
	up.Id = q.Id
	return up
}

// gatewayAnswer builds the "come to me" A answer (gateway IP, TTL 60)
// and records the source→domain association for SNI-less takeover.
func (e *Engine) gatewayAnswer(q *dns.Msg, resp *dns.Msg, srcIP net.IP, name string) *dns.Msg {
	e.Counters.GatewayAnswers.Add(1)
	e.assoc.Record(srcIP, name)
	if e.gatewayIP == nil {
		resp.Rcode = dns.RcodeServerFailure
		return resp
	}
	rr := &dns.A{
		Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
		A:   e.gatewayIP,
	}
	resp.Answer = append(resp.Answer, rr)
	return resp
}

// ResolveReal returns the real A addresses of a foreign name, for the
// takeover proxy's dialing and target validation. It uses the answer
// cache first, then the foreign resolver — never this engine's own
// split-horizon answers (loop prevention).
func (e *Engine) ResolveReal(ctx context.Context, name string) ([]net.IP, error) {
	name = normalizeDomain(name)
	if cached := e.answers.get(name, dns.TypeA); cached != nil {
		if ips := aRecords(cached); len(ips) > 0 {
			return ips, nil
		}
	}
	q := new(dns.Msg)
	q.SetQuestion(dns.Fqdn(name), dns.TypeA)
	up, err := e.foreign.Exchange(ctx, q, nil)
	if err != nil {
		return nil, err
	}
	ips := aRecords(up)
	if len(ips) > 0 {
		e.answers.put(name, dns.TypeA, up)
	}
	return ips, nil
}

// ServeDNS implements dns.Handler.
func (e *Engine) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	src := remoteIP(w.RemoteAddr())
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	m := e.Decide(ctx, r, src)
	_ = w.WriteMsg(m)
}

func remoteIP(a net.Addr) net.IP {
	switch t := a.(type) {
	case *net.TCPAddr:
		return t.IP
	case *net.UDPAddr:
		return t.IP
	}
	if s := a.String(); s != "" {
		if host, _, err := net.SplitHostPort(s); err == nil {
			return net.ParseIP(host)
		}
		return net.ParseIP(s)
	}
	return nil
}

// Servers bundles the running DNS listeners of one engine.
type Servers struct {
	dot   *dns.Server
	plain []*dns.Server
}

// StartServers starts the DoT listener (always) and the plain DNS
// listener (only when PlainDNSAddr is set — tests / trusted LAN).
// tlsCfg supplies the gateway certificate (hot-reloadable via
// tls.Config.GetCertificate).
func (e *Engine) StartServers(tlsCfg *tls.Config) (*Servers, error) {
	s := &Servers{}
	dot := &dns.Server{
		Addr:      e.cfg.DoTAddr,
		Net:       "tcp-tls",
		TLSConfig: tlsCfg,
		Handler:   e,
	}
	s.dot = dot
	go func() { _ = dot.ListenAndServe() }()

	if e.cfg.PlainDNSAddr != "" {
		for _, network := range []string{"udp", "tcp"} {
			srv := &dns.Server{Addr: e.cfg.PlainDNSAddr, Net: network, Handler: e}
			s.plain = append(s.plain, srv)
			go func(srv *dns.Server) { _ = srv.ListenAndServe() }(srv)
		}
	}
	// Give listeners a moment to bind so a port conflict surfaces here
	// instead of as a silent dead gateway.
	time.Sleep(50 * time.Millisecond)
	if dot.Listener == nil && dot.PacketConn == nil {
		// ListenAndServe is still racing; do a direct bind check.
		ln, err := tls.Listen("tcp", e.cfg.DoTAddr, tlsCfg)
		if err != nil {
			return nil, err
		}
		_ = ln.Close()
	}
	return s, nil
}

// Shutdown stops the DNS listeners.
func (s *Servers) Shutdown() {
	if s == nil {
		return
	}
	if s.dot != nil {
		_ = s.dot.Shutdown()
	}
	for _, p := range s.plain {
		_ = p.Shutdown()
	}
}
