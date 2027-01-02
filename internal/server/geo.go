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

// countryForNode picks the node's most public address: the relay host users
// connect to first, then its v6 relay host, then the registered address.
func (g *geoResolver) countryForNode(n *db.Node) string {
	if n == nil {
		return ""
	}
	for _, h := range []string{n.RelayHost, n.RelayHostV6, n.Address} {
		if cc := g.countryForHost(hostOnly(h)); cc != "" {
			return cc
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
