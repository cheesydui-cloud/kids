package server

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"nft/internal/db"
	"nft/internal/geoip"
)

// geoResolver turns node hosts and exit hosts into ISO country codes for
// the topology page's flag markers. Lookups are offline (embedded table);
// hostnames are resolved through the system resolver and cached, because a
// topology render must never block on DNS for long. A host that cannot be
// resolved or has no table coverage yields "" — the UI then shows no flag
// rather than a guessed one.
type geoResolver struct {
	mu    sync.Mutex
	cache map[string]geoCacheEntry
}

type geoCacheEntry struct {
	cc  string
	exp time.Time
}

var sharedGeo = &geoResolver{cache: map[string]geoCacheEntry{}}

const (
	geoCacheHitTTL  = 6 * time.Hour
	geoCacheMissTTL = 10 * time.Minute
	geoDNSTimeout   = 2500 * time.Millisecond
)

// countryForHost resolves a host (IP literal or DNS name, port tolerated)
// to a country code.
func (g *geoResolver) countryForHost(host string) string {
	host = hostOnly(host)
	if host == "" {
		return ""
	}
	now := time.Now()
	g.mu.Lock()
	if e, ok := g.cache[host]; ok && now.Before(e.exp) {
		g.mu.Unlock()
		return e.cc
	}
	g.mu.Unlock()

	cc := ""
	if ip, err := netip.ParseAddr(host); err == nil {
		cc = geoip.Country(ip)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), geoDNSTimeout)
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		cancel()
		if err == nil {
			for _, ip := range ips {
				if a, ok := netipxFromIP(ip); ok {
					if c := geoip.Country(a); c != "" {
						cc = c
						break
					}
				}
			}
		}
	}

	ttl := geoCacheHitTTL
	if cc == "" {
		ttl = geoCacheMissTTL
	}
	g.mu.Lock()
	g.cache[host] = geoCacheEntry{cc: cc, exp: now.Add(ttl)}
	g.mu.Unlock()
	return cc
}

// countryForNode picks the country the topology flag shows for a node.
// Since v0.26.6 that is the node's EGRESS country: a dual-IP node's flag
// must sit where its traffic (and the segment probes) actually leave from,
// not where the previous hop dials in. The chain follows the effective
// egress precedence — manual override, then the agent-probed address,
// then the panel-observed connection source — with probed/observed values
// counting only when they are public IPv4 (v0.26.7: a NAT box's private
// self-probe must never steer the flag). When no egress yields a country,
// fall back to the entry side — the relay host users connect to first,
// then its v6 relay host, then the registered address.
func (g *geoResolver) countryForNode(n *db.Node) string {
	if n == nil {
		return ""
	}
	candidates := []string{n.EgressIP}
	if publicIPv4(strings.TrimSpace(n.EgressIPProbed)) {
		candidates = append(candidates, n.EgressIPProbed)
	}
	if publicIPv4(strings.TrimSpace(n.EgressIPObserved)) {
		candidates = append(candidates, n.EgressIPObserved)
	}
	candidates = append(candidates, n.RelayHost, n.RelayHostV6, n.Address)
	for _, h := range candidates {
		if cc := g.countryForHost(hostOnly(h)); cc != "" {
			return cc
		}
	}
	return ""
}

// ipv4ForHost resolves a host (IP literal or DNS name, port tolerated) to
// its first IPv4 address, or "" when it cannot be resolved. Literals are
// returned as-is (v6 literals yield ""). Used where an actual address is
// needed — the node detail page's entry IP — rather than just a country.
func (g *geoResolver) ipv4ForHost(host string) string {
	host = hostOnly(host)
	if host == "" {
		return ""
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4() {
			return ip.String()
		}
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), geoDNSTimeout)
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	cancel()
	if err != nil {
		return ""
	}
	for _, ip := range ips {
		if a, ok := netipxFromIP(ip); ok && a.Is4() {
			return a.String()
		}
	}
	return ""
}

// hostOnly strips an optional port (and brackets) from a host[:port] value.
func hostOnly(h string) string {
	h = strings.TrimSpace(h)
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return strings.Trim(h, "[]")
}

func netipxFromIP(ip net.IP) (netip.Addr, bool) {
	if ip == nil {
		return netip.Addr{}, false
	}
	return netip.AddrFromSlice(ip)
}
