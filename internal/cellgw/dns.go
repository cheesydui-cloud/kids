package cellgw

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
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
	Queries atomic.Uint64
	// Delivered counts answers actually written back (audit D7):
	// Queries is an ARRIVAL count (refused, rate-limited, FORMERR
	// and failed writes all included) and the card now labels it
	// that way instead of presenting it as served queries.
	Delivered     atomic.Uint64
	DirectAnswers atomic.Uint64
	// DirectFallback counts direct answers that only exist because
	// the domestic DoH path failed and the foreign resolver's answer
	// was handed to the phone (audit L3 fallback, split out in
	// v0.25.10 so the panel can see a domestic-DNS outage).
	DirectFallback atomic.Uint64
	GatewayAnswers atomic.Uint64
	AdsBlocked     atomic.Uint64
	Refused        atomic.Uint64 // non-whitelisted sources
	RateLimited    atomic.Uint64 // sources over the per-source query rate
	TakeoverConns  atomic.Uint64
	TakeoverBytes  atomic.Uint64
	// Takeover gate observability (v0.25.10): TakeoverConns only ever
	// counted connections whose upstream dial SUCCEEDED, so the panel
	// number the operator read as "takeover connections" was really
	// "takeover successes" — a connection that arrived and died at
	// the whitelist re-check, the caps, target recovery or the dial
	// left no trace anywhere but the child's log. Each gate now has
	// its own counter plus the most recent refusal reason, so
	// "arrived" and "where it died" are both panel-visible.
	TakeoverArrived       atomic.Uint64 // every connection handle() saw
	TakeoverRefusedSource atomic.Uint64 // whitelist re-check (audit M5)
	TakeoverRefusedLimit  atomic.Uint64 // global cap + per-source cap
	TakeoverNoTarget      atomic.Uint64 // dst recovery / sniff / no target / target resolution
	TakeoverDialFails     atomic.Uint64 // upstream dial failed on every candidate IP
	takeoverLastSourceErr atomic.Value  // string
	takeoverLastLimitErr  atomic.Value  // string
	takeoverLastTargetErr atomic.Value  // string
	takeoverLastDialErr   atomic.Value  // string
	// DoT listener observability (v0.25.7): until these existed, a
	// client dying inside the TLS handshake was indistinguishable
	// from a client that never connected — the panel just showed
	// queries=0 with no layer to blame.
	DoTConns            atomic.Uint64 // TCP accepts on the DoT listener
	DoTHandshakeFails   atomic.Uint64 // accepted, but TLS handshake never completed
	dotLastHandshakeErr atomic.Value  // string: most recent handshake failure reason
}

// noteDoTHandshakeFailure records a failed DoT TLS handshake and
// keeps the reason for the panel.
func (c *Counters) noteDoTHandshakeFailure(err error) {
	c.DoTHandshakeFails.Add(1)
	if err != nil {
		c.dotLastHandshakeErr.Store(err.Error())
	}
}

func (c *Counters) lastDoTHandshakeError() string {
	if v := c.dotLastHandshakeErr.Load(); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// noteTakeover* record one takeover gate refusal: bump the gate's
// counter and keep the reason (target / source / exit kind / raw
// error, truncated) for the panel.
func (c *Counters) noteTakeoverRefusedSource(reason string) {
	c.TakeoverRefusedSource.Add(1)
	c.takeoverLastSourceErr.Store(truncateReason(reason))
}

func (c *Counters) noteTakeoverRefusedLimit(reason string) {
	c.TakeoverRefusedLimit.Add(1)
	c.takeoverLastLimitErr.Store(truncateReason(reason))
}

func (c *Counters) noteTakeoverNoTarget(reason string) {
	c.TakeoverNoTarget.Add(1)
	c.takeoverLastTargetErr.Store(truncateReason(reason))
}

func (c *Counters) noteTakeoverDialFail(reason string) {
	c.TakeoverDialFails.Add(1)
	c.takeoverLastDialErr.Store(truncateReason(reason))
}

func loadReason(v *atomic.Value) string {
	if s := v.Load(); s != nil {
		if str, ok := s.(string); ok {
			return str
		}
	}
	return ""
}

type CountersSnapshot struct {
	Queries        uint64 `json:"queries"`
	Delivered      uint64 `json:"delivered"`
	DirectAnswers  uint64 `json:"direct_answers"`
	DirectFallback uint64 `json:"direct_fallback"`
	GatewayAnswers uint64 `json:"gateway_answers"`
	AdsBlocked     uint64 `json:"ads_blocked"`
	Refused        uint64 `json:"refused"`
	RateLimited    uint64 `json:"rate_limited"`
	TakeoverConns  uint64 `json:"takeover_conns"`
	TakeoverBytes  uint64 `json:"takeover_bytes"`
	// v0.25.10 takeover gates. TakeoverConns keeps its historic JSON
	// name but is now labelled 接管成功 on the card: it only ever
	// counted post-dial successes.
	TakeoverArrived         uint64 `json:"takeover_arrived"`
	TakeoverRefusedSource   uint64 `json:"takeover_refused_source"`
	TakeoverRefusedLimit    uint64 `json:"takeover_refused_limit"`
	TakeoverNoTarget        uint64 `json:"takeover_no_target"`
	TakeoverDialFails       uint64 `json:"takeover_dial_failures"`
	TakeoverLastSourceError string `json:"takeover_last_source_error,omitempty"`
	TakeoverLastLimitError  string `json:"takeover_last_limit_error,omitempty"`
	TakeoverLastNoTargetErr string `json:"takeover_last_no_target_error,omitempty"`
	TakeoverLastDialError   string `json:"takeover_last_dial_error,omitempty"`
	DoTConns                uint64 `json:"dot_conns"`
	DoTHandshakeFails       uint64 `json:"dot_handshake_failures"`
	DoTHandshakeLastError   string `json:"dot_handshake_last_error,omitempty"`
}

func (c *Counters) Snapshot() CountersSnapshot {
	return CountersSnapshot{
		Queries:                 c.Queries.Load(),
		Delivered:               c.Delivered.Load(),
		DirectAnswers:           c.DirectAnswers.Load(),
		DirectFallback:          c.DirectFallback.Load(),
		GatewayAnswers:          c.GatewayAnswers.Load(),
		AdsBlocked:              c.AdsBlocked.Load(),
		Refused:                 c.Refused.Load(),
		RateLimited:             c.RateLimited.Load(),
		TakeoverConns:           c.TakeoverConns.Load(),
		TakeoverBytes:           c.TakeoverBytes.Load(),
		TakeoverArrived:         c.TakeoverArrived.Load(),
		TakeoverRefusedSource:   c.TakeoverRefusedSource.Load(),
		TakeoverRefusedLimit:    c.TakeoverRefusedLimit.Load(),
		TakeoverNoTarget:        c.TakeoverNoTarget.Load(),
		TakeoverDialFails:       c.TakeoverDialFails.Load(),
		TakeoverLastSourceError: loadReason(&c.takeoverLastSourceErr),
		TakeoverLastLimitError:  loadReason(&c.takeoverLastLimitErr),
		TakeoverLastNoTargetErr: loadReason(&c.takeoverLastTargetErr),
		TakeoverLastDialError:   loadReason(&c.takeoverLastDialErr),
		DoTConns:                c.DoTConns.Load(),
		DoTHandshakeFails:       c.DoTHandshakeFails.Load(),
		DoTHandshakeLastError:   c.lastDoTHandshakeError(),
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

	answers  *answerCache
	verdicts *verdictCache
	assoc    *assocCache
	qps      *sourceRateLimiter

	Counters Counters

	// events is the recent-events ring (v0.25.10) shared by the DNS
	// side, the takeover proxy and — via Service wiring — the exit
	// prober: one timeline for the whole child, shipped in Status.
	events *EventLog

	obsMu     sync.Mutex
	observed  map[string]struct{} // client /24s seen (whitelist assistant)
	gatewayIP net.IP
}

// NewEngine wires an engine. cn/foreign may be nil to build them from
// the profile's configured upstreams (each primary wrapped with its
// configured backup, audit L3).
func NewEngine(cfg ProfileConfig, sets RuleSets, cn, foreign Resolver) *Engine {
	cfg.withDefaults()
	if cn == nil {
		cn = NewDoHResolver(cfg.CNUpstreamDoH)
		if cfg.CNUpstreamDoHBackup != "" && cfg.CNUpstreamDoHBackup != cfg.CNUpstreamDoH {
			cn = NewFailoverResolver(cn, NewDoHResolver(cfg.CNUpstreamDoHBackup))
		}
	}
	if foreign == nil {
		foreign = NewUDPResolver(cfg.ForeignUpstream)
		if cfg.ForeignUpstreamBackup != "" && cfg.ForeignUpstreamBackup != cfg.ForeignUpstream {
			foreign = NewFailoverResolver(foreign, NewUDPResolver(cfg.ForeignUpstreamBackup))
		}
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
		verdicts:  newVerdictCache(4096),
		assoc:     newAssocCache(cfg.assocWindow(), 4096),
		qps:       newSourceRateLimiter(cfg.QueryRatePerSec, cfg.QueryBurst, 8192),
		observed:  map[string]struct{}{},
		events:    NewEventLog(),
	}
	if cfg.GatewayIP != "" {
		e.gatewayIP = net.ParseIP(cfg.GatewayIP).To4()
	}
	return e
}

// Assoc exposes the association cache (the takeover proxy consults it).
func (e *Engine) Assoc() *assocCache { return e.assoc }

// Events returns the child's recent-events ring (v0.25.10). The exit
// prober is wired to the same ring by the Service so probe fallbacks
// land on the same timeline as DNS/takeover events.
func (e *Engine) Events() *EventLog { return e.events }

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

// AllowedSource is the exported whitelist check. The takeover proxy
// re-checks every connection against the same list the DNS side uses
// (audit M5): nftables is the first wall, not the only one — if the
// takeover address is ever exposed without the rules (or the rules
// fail to apply), the proxy must still refuse strangers itself.
func (e *Engine) AllowedSource(src net.IP) bool { return e.allowedSource(src) }

// Decide is the pure decision core for one A question, separated from
// the wire so tests can drive it without sockets. It returns the
// response message to send (already addressed as a reply to q).
func (e *Engine) Decide(ctx context.Context, q *dns.Msg, srcIP net.IP) *dns.Msg {
	e.Counters.Queries.Add(1)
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
	// Observation bookkeeping only for sources that PASSED the gate
	// (audit D8): recording before the check put refused strangers'
	// /24s into the whitelist helper list, where an operator could
	// bulk-approve scanner networks. In observe mode every source
	// passes allowedSource, so observation capture still works.
	e.noteObserved(srcIP)
	// Per-source query rate limit (audit L1). Over-rate queries get the
	// same REFUSED a non-whitelisted source gets: cheap to generate,
	// and a well-behaved resolver backs off.
	if !e.qps.Allow(srcIP) {
		e.Counters.RateLimited.Add(1)
		resp.Rcode = dns.RcodeRefused
		return resp
	}

	question := q.Question[0]
	name := normalizeDomain(question.Name)
	qtype := question.Qtype

	// AAAA / HTTPS / SVCB: always NODATA — blocks IPv6 bypass and most
	// ECH config discovery (design §2). The empty answer carries an
	// SOA with a short negative TTL (v0.25.10): without one, RFC 2308
	// gives the client no cacheable negative lifetime, and iOS
	// re-asks AAAA+HTTPS on essentially every connection attempt —
	// inflating the query count (a large share of the real node's
	// 344 queries), the radio wakeups and the per-source rate-limit
	// pressure, for answers that never change.
	if qtype == dns.TypeAAAA || qtype == dns.TypeHTTPS || qtype == dns.TypeSVCB {
		resp.Ns = append(resp.Ns, negativeSOA(question.Name))
		return resp
	}
	// Anything that is not A passes through as-is; the takeover only
	// rewrites A answers. The upstream is chosen by the name's
	// affiliation (v0.25.10): domestic names' MX/TXT/SRV used to be
	// sent to the foreign resolver too, where they are slower and
	// more pollution-prone on a domestic network — the panel showed
	// nothing, the apps just spun. Lists and an existing A-verdict
	// decide; unknown names keep the historic foreign path. This
	// branch only READS the verdict cache: a non-A query never mints
	// an A decision.
	if qtype != dns.TypeA {
		var up *dns.Msg
		var err error
		if e.customDir.Contains(name) || e.sets.GeositeCN.Contains(name) || e.verdictIsCN(name) {
			up, err = e.cn.Exchange(ctx, q, clientSubnetOf(srcIP))
		} else {
			up, err = e.foreign.Exchange(ctx, q, nil)
		}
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
	//
	// Audit S1: this path must NEVER hand the phone the cached real
	// answer. What is cached here is the DECISION (verdicts), and the
	// answer is re-generated from it on every query: domestic →
	// directAnswer, foreign → gatewayAnswer (gateway IP, TTL 60). The
	// raw upstream answer goes only into the answers cache, which just
	// ResolveReal (takeover dialing) reads.
	if isCN, ok := e.verdicts.get(name); ok {
		if isCN {
			return e.directAnswer(ctx, q, resp, srcIP)
		}
		return e.gatewayAnswer(q, resp, srcIP, name)
	}
	up, err := e.foreign.Exchange(ctx, q, nil)
	if err != nil || up == nil {
		resp.Rcode = dns.RcodeServerFailure
		return resp
	}
	ips := aRecords(up)
	if len(ips) == 0 {
		// NODATA/NXDOMAIN from upstream: pass it through untouched and
		// do not cache a decision (there is nothing to decide).
		up.Id = q.Id
		return up
	}
	isCN := false
	for _, ip := range ips {
		if e.sets.GeoIPCN.Contains(ip) {
			isCN = true
			break
		}
	}
	e.verdicts.put(name, isCN, verdictTTL(up))
	if isCN {
		return e.directAnswer(ctx, q, resp, srcIP)
	}
	// 6. Foreign: point at the gateway and remember the association.
	e.answers.put(name, dns.TypeA, up) // real answer cached for the proxy only
	return e.gatewayAnswer(q, resp, srcIP, name)
}

// directAnswer resolves through the domestic DoH resolver with ECS set
// to the client's /24 (design §2). If the domestic path fails entirely,
// it falls back to the foreign resolver's answer rather than failing
// the query (audit L3: with a single CN upstream, its outage used to
// SERVFAIL every domestic name and the phone looked fully offline).
// The fallback answer is still a real address for the name — the phone
// connects directly either way; only CDN localization is degraded.
func (e *Engine) directAnswer(ctx context.Context, q *dns.Msg, resp *dns.Msg, srcIP net.IP) *dns.Msg {
	up, err := e.cn.Exchange(ctx, q, clientSubnetOf(srcIP))
	fallback := false
	if err != nil || up == nil {
		up, err = e.foreign.Exchange(ctx, q, nil)
		if err != nil || up == nil {
			// Count NOTHING (v0.25.10): the counter used to be bumped
			// before the upstream call, so a SERVFAIL was displayed as
			// a delivered direct answer — "counted but never answered"
			// is exactly the dishonesty this release removes.
			resp.Rcode = dns.RcodeServerFailure
			return resp
		}
		fallback = true
	}
	// The L3 fallback (domestic DoH down → foreign answer handed to
	// the phone) gets its own counter (v0.25.10): it used to be
	// indistinguishable from a normal direct answer on the panel,
	// while on the phone it presents as intermittent direct-connect
	// failures during a domestic-DNS outage.
	e.Counters.DirectAnswers.Add(1)
	if fallback {
		e.Counters.DirectFallback.Add(1)
	}
	up.Id = q.Id
	return up
}

// gatewayAnswer builds the "come to me" A answer (gateway IP, TTL 60)
// and records the source→domain association for SNI-less takeover.
func (e *Engine) gatewayAnswer(q *dns.Msg, resp *dns.Msg, srcIP net.IP, name string) *dns.Msg {
	if e.gatewayIP == nil {
		// Was counted + associated BEFORE this check (v0.25.10 fix):
		// the panel's 网关答 rose while the phone got a SERVFAIL.
		resp.Rcode = dns.RcodeServerFailure
		return resp
	}
	e.Counters.GatewayAnswers.Add(1)
	e.assoc.Record(srcIP, name)
	rr := &dns.A{
		Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
		A:   e.gatewayIP,
	}
	resp.Answer = append(resp.Answer, rr)
	return resp
}

// verdictIsCN reports a previously cached A-decision for the name.
// Read-only helper for the non-A passthrough's upstream choice.
func (e *Engine) verdictIsCN(name string) bool {
	isCN, ok := e.verdicts.get(name)
	return ok && isCN
}

// negativeSOA builds the authority record that gives a synthesized
// NODATA answer a cacheable negative lifetime (RFC 2308): the SOA
// owner is the queried name itself (the filtering-resolver
// convention), TTL and MINIMUM both 60s — aligned with the gateway
// answer TTL so clients re-check on the same cadence the gateway
// expects, instead of on every connection attempt.
func negativeSOA(qname string) *dns.SOA {
	return &dns.SOA{
		Hdr:     dns.RR_Header{Name: qname, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60},
		Ns:      "ns." + qname,
		Mbox:    "hostmaster." + qname,
		Serial:  1,
		Refresh: 60,
		Retry:   60,
		Expire:  60,
		Minttl:  60,
	}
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
	if err := w.WriteMsg(m); err == nil {
		e.Counters.Delivered.Add(1)
	}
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

// dotHandshakeTimeout bounds one eager TLS handshake. A peer that
// connects and stalls (port scanners do exactly this) can park the
// accept loop for at most this long; real DoT clients finish in
// well under a second.
const dotHandshakeTimeout = 10 * time.Second

// dotListener terminates TLS for the DoT server with observability.
// tls.NewListener handshakes lazily inside the serve goroutine,
// where a failure just looks like a dead connection: before v0.25.7
// the panel could not distinguish "no phone ever knocked" from
// "phones knock and die in the handshake" — both showed queries=0.
// Here every accepted TCP connection is counted, the handshake is
// performed eagerly, and a failure is counted with its reason kept
// on the Counters for the status report. Successful handshakes
// return the *tls.Conn miekg/dns expects from a tcp-tls listener,
// so the serve path downstream is unchanged.
//
// Accept errors get the same "name the layer" treatment (v0.25.8):
// miekg/dns's serveTCP only retries an Accept error that is a
// Temporary net.Error and treats every other one as fatal — it
// returns, and its deferred Close tears the listener down. A
// queued connection the peer resets before accept (port scanners
// and flaky carrier NATs produce these constantly) can surface
// from the raw listener as ECONNABORTED / ECONNRESET, whose
// Temporary() classification is not guaranteed. dotListener
// therefore swallows the transient class itself, with a capped
// backoff, and only ever hands serveTCP a connection or a
// genuinely fatal error (listener closed, bad fd, ...).
type dotListener struct {
	net.Listener
	tlsCfg *tls.Config
	stats  *Counters
	events *EventLog // v0.25.10: handshake failures join the child's event ring
}

// Backoff bounds for retrying a transient Accept error inside
// dotListener. The ceiling matters: a persistent resource error
// (EMFILE) must degrade to slow retries, not a hot spin — and not
// a dead listener either, since the condition can clear.
const (
	dotAcceptBackoffMin = 10 * time.Millisecond
	dotAcceptBackoffMax = time.Second
)

// isTransientAcceptError reports whether an Accept error from the
// raw listener is the transient class a long-lived listener must
// survive: a peer that vanished before accept (ECONNABORTED /
// ECONNRESET), a signal interruption, or momentary resource
// exhaustion (EMFILE / ENFILE). A closed listener is NOT
// transient: shutdown must stay fatal so serveTCP exits.
func isTransientAcceptError(err error) bool {
	if errors.Is(err, net.ErrClosed) {
		return false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ECONNABORTED, syscall.ECONNRESET,
			syscall.EINTR, syscall.EAGAIN,
			syscall.EMFILE, syscall.ENFILE:
			return true
		}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return ne.Temporary()
	}
	return false
}

func (l *dotListener) Accept() (net.Conn, error) {
	var backoff time.Duration
	for {
		raw, err := l.Listener.Accept()
		if err != nil {
			if isTransientAcceptError(err) {
				if backoff == 0 {
					backoff = dotAcceptBackoffMin
				} else if backoff *= 2; backoff > dotAcceptBackoffMax {
					backoff = dotAcceptBackoffMax
				}
				time.Sleep(backoff)
				continue
			}
			return nil, err
		}
		backoff = 0
		l.stats.DoTConns.Add(1)
		conn := tls.Server(raw, l.tlsCfg)
		_ = conn.SetReadDeadline(time.Now().Add(dotHandshakeTimeout))
		if err := conn.Handshake(); err != nil {
			l.stats.noteDoTHandshakeFailure(err)
			l.events.Add("DoT 握手失败（来源 %v）：%v", raw.RemoteAddr(), err)
			_ = conn.Close()
			continue
		}
		_ = conn.SetReadDeadline(time.Time{})
		return conn, nil
	}
}

// Servers bundles the running DNS listeners of one engine.
type Servers struct {
	dot   *dns.Server
	plain []*dns.Server
	// errCh receives every serve goroutine's exit (audit D2): a DNS
	// server that dies after a successful bind must surface as a
	// service failure, not as a silently dead listener under a
	// "running" status.
	errCh chan error
}

// Errors returns the channel serve goroutine exits are reported on.
func (s *Servers) Errors() <-chan error { return s.errCh }

// StartServers starts the DoT listener (always) and the plain DNS
// listener (only when PlainDNSAddr is set — tests / trusted LAN).
// tlsCfg supplies the gateway certificate (hot-reloadable via
// tls.Config.GetCertificate).
//
// Listeners are bound SYNCHRONOUSLY before serving (audit L10): the
// old code launched ListenAndServe in a goroutine, slept 50ms, then
// probed with a second bind — racy (go test -race flags the Listener
// field access) and able to miss a taken port on a slow machine,
// leaving a silently dead gateway. Now a port conflict is a plain
// error return from this function, every time.
func (e *Engine) StartServers(tlsCfg *tls.Config) (*Servers, error) {
	if tlsCfg == nil {
		return nil, fmt.Errorf("cellgw: DoT needs a TLS config")
	}
	s := &Servers{}
	tcpLn, err := net.Listen("tcp", e.cfg.DoTAddr)
	if err != nil {
		return nil, fmt.Errorf("cellgw: DoT listen %s: %w", e.cfg.DoTAddr, err)
	}
	dot := &dns.Server{Net: "tcp-tls", TLSConfig: tlsCfg, Handler: e}
	// miekg/dns wraps the plain listener itself for tcp-tls; mirror
	// exactly what its ListenAndServe does, just bound up front —
	// with one deliberate difference (v0.25.7): a dotListener
	// terminates TLS eagerly instead of tls.NewListener's lazy
	// handshake, so connection attempts and handshake failures are
	// counted (see dotListener). The bind itself is unchanged and
	// still synchronous: a taken port is an error return above,
	// before any of this runs.
	dot.Listener = &dotListener{Listener: tcpLn, tlsCfg: tlsCfg, stats: &e.Counters, events: e.events}
	s.dot = dot
	s.errCh = make(chan error, 4)
	go func() { s.errCh <- dot.ActivateAndServe() }()

	if e.cfg.PlainDNSAddr != "" {
		pc, err := net.ListenPacket("udp", e.cfg.PlainDNSAddr)
		if err != nil {
			s.Shutdown()
			return nil, fmt.Errorf("cellgw: plain DNS listen %s (udp): %w", e.cfg.PlainDNSAddr, err)
		}
		udpSrv := &dns.Server{Net: "udp", PacketConn: pc, Handler: e}
		s.plain = append(s.plain, udpSrv)
		go func() { s.errCh <- udpSrv.ActivateAndServe() }()

		ln, err := net.Listen("tcp", e.cfg.PlainDNSAddr)
		if err != nil {
			s.Shutdown()
			return nil, fmt.Errorf("cellgw: plain DNS listen %s (tcp): %w", e.cfg.PlainDNSAddr, err)
		}
		tcpSrv := &dns.Server{Net: "tcp", Listener: ln, Handler: e}
		s.plain = append(s.plain, tcpSrv)
		go func() { s.errCh <- tcpSrv.ActivateAndServe() }()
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
