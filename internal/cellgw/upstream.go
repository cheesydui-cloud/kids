package cellgw

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/miekg/dns"
)

// Resolver is the upstream resolution seam. The DNS engine talks to two
// independent resolvers (design §2): a domestic DoH resolver queried with
// ECS, and a plain resolver for foreign names. Tests substitute fakes.
type Resolver interface {
	// Exchange sends a DNS query and returns the response. clientSubnet,
	// when non-nil, is attached as EDNS0 ECS (the client's /24).
	Exchange(ctx context.Context, q *dns.Msg, clientSubnet net.IP) (*dns.Msg, error)
}

// DoHResolver is a DNS-over-HTTPS (RFC 8484) client. It always dials the
// endpoint directly with the system resolver for the endpoint's own name
// — it never flows through the cellgw engine, so no resolution loop is
// possible.
type DoHResolver struct {
	URL    string
	Client *http.Client
}

func NewDoHResolver(url string) *DoHResolver {
	// 2s per attempt (was 5s): with the primary/backup pair below, a
	// dead upstream fails over fast instead of stalling every phone
	// query for 5–6s (audit L3).
	return &DoHResolver{URL: url, Client: &http.Client{Timeout: 2 * time.Second}}
}

func (r *DoHResolver) Exchange(ctx context.Context, q *dns.Msg, clientSubnet net.IP) (*dns.Msg, error) {
	m := q.Copy()
	m.Id = dns.Id()
	if clientSubnet != nil {
		setECS(m, clientSubnet)
	}
	wire, err := m.Pack()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")
	resp, err := r.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("doh %s: status %d", r.URL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	out := new(dns.Msg)
	if err := out.Unpack(body); err != nil {
		return nil, err
	}
	return out, nil
}

// UDPResolver is a plain DNS resolver against a fixed host:port, UDP by
// default or TCP when the address carries a "tcp://" prefix. Used for
// foreign names: its answers feed takeover dialing and the geoip
// second-stage check.
type UDPResolver struct {
	Addr   string // host:port
	Client *dns.Client
}

func NewUDPResolver(addr string) *UDPResolver {
	net_ := "udp"
	if strings.HasPrefix(addr, "tcp://") {
		net_ = "tcp"
		addr = strings.TrimPrefix(addr, "tcp://")
	}
	return &UDPResolver{Addr: addr, Client: &dns.Client{Net: net_, Timeout: 2 * time.Second}}
}

func (r *UDPResolver) Exchange(ctx context.Context, q *dns.Msg, clientSubnet net.IP) (*dns.Msg, error) {
	m := q.Copy()
	m.Id = dns.Id()
	if clientSubnet != nil {
		setECS(m, clientSubnet)
	}
	resp, _, err := r.Client.ExchangeContext(ctx, m, r.Addr)
	return resp, err
}

// failoverResolver tries the primary resolver and falls back to the
// backup only when the primary errors or returns nothing usable. Each
// attempt carries the resolver's own short (2s) timeout, so a dead
// primary adds at most ~2s before the backup answers — versus the old
// single-upstream behaviour where one dead resolver stalled every
// query for the full 5–6s (audit L3).
type failoverResolver struct {
	primary Resolver
	backup  Resolver
}

// NewFailoverResolver wraps primary with backup; a nil/identical backup
// returns primary unwrapped.
func NewFailoverResolver(primary, backup Resolver) Resolver {
	if backup == nil || backup == primary {
		return primary
	}
	return &failoverResolver{primary: primary, backup: backup}
}

func (r *failoverResolver) Exchange(ctx context.Context, q *dns.Msg, clientSubnet net.IP) (*dns.Msg, error) {
	resp, err := r.primary.Exchange(ctx, q, clientSubnet)
	if err == nil && resp != nil && responseMatchesQuery(q, resp) {
		return resp, nil
	}
	resp, err = r.backup.Exchange(ctx, q, clientSubnet)
	if err == nil && resp != nil && !responseMatchesQuery(q, resp) {
		return nil, fmt.Errorf("cellgw: upstream response does not match the query")
	}
	return resp, err
}

// setECS attaches an EDNS0 CLIENT-SUBNET option carrying the client's
// /24 (source prefix length 24, scope 0) — enough for the upstream CDN
// to localize answers to the phone's area without handing it the exact
// NAT address (design §2).
func setECS(m *dns.Msg, client net.IP) {
	ip4 := client.To4()
	if ip4 == nil {
		return
	}
	o := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT}}
	o.Option = append(o.Option, &dns.EDNS0_SUBNET{
		Code:          dns.EDNS0SUBNET,
		Family:        1, // IPv4
		SourceNetmask: 24,
		SourceScope:   0,
		Address:       ip4.Mask(net.CIDRMask(24, 32)),
	})
	// Replace any existing OPT record but keep the client's other
	// EDNS options (audit D8): the pre-fix code truncated m.Extra to
	// just this OPT, silently dropping e.g. DNS cookies the client
	// sent. Other (non-OPT) extra records are untouched either way.
	var kept []dns.RR
	for _, rr := range m.Extra {
		if _, isOPT := rr.(*dns.OPT); !isOPT {
			kept = append(kept, rr)
		}
	}
	m.Extra = append(kept, o)
}

// clientSubnetOf returns the /24-masked source IP for ECS, or nil.
func clientSubnetOf(src net.IP) net.IP {
	ip4 := src.To4()
	if ip4 == nil {
		return nil
	}
	return ip4.Mask(net.CIDRMask(24, 32))
}

// firstA returns the first A record address in a DNS response.
func firstA(m *dns.Msg) net.IP {
	if m == nil {
		return nil
	}
	for _, rr := range m.Answer {
		if a, ok := rr.(*dns.A); ok {
			return a.A
		}
	}
	return nil
}

// aRecords returns the A addresses in a response that belong to the
// queried name or its CNAME chain (audit D6). The pre-fix version
// collected EVERY A record in the Answer section: a poisoned or
// off-path response could smuggle unrelated addresses into both the
// geoip verdict and the takeover dial set. Records owned by names
// outside the chain are ignored.
func aRecords(m *dns.Msg) []net.IP {
	var out []net.IP
	if m == nil || len(m.Question) == 0 {
		return out
	}
	allowed := map[string]bool{dns.CanonicalName(m.Question[0].Name): true}
	// Walk the chain in order: a CNAME extends the allowed set only
	// when its owner is already allowed.
	for _, rr := range m.Answer {
		if c, ok := rr.(*dns.CNAME); ok && allowed[dns.CanonicalName(c.Hdr.Name)] {
			allowed[dns.CanonicalName(c.Target)] = true
		}
	}
	for _, rr := range m.Answer {
		if a, ok := rr.(*dns.A); ok && allowed[dns.CanonicalName(a.Hdr.Name)] {
			out = append(out, a.A)
		}
	}
	return out
}

// responseMatchesQuery reports whether an upstream response answers
// the question that was asked (audit D6): same name and type in the
// Question section. miekg/dns already matches the transaction ID; the
// content check stops a confused or malicious upstream from answering
// a different name than the one queried.
func responseMatchesQuery(q, resp *dns.Msg) bool {
	if q == nil || resp == nil || len(q.Question) == 0 || len(resp.Question) == 0 {
		return false
	}
	qq, rq := q.Question[0], resp.Question[0]
	return qq.Qtype == rq.Qtype && dns.CanonicalName(qq.Name) == dns.CanonicalName(rq.Name)
}
