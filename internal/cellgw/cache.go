package cellgw

import (
	"net"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// answerCache is a bounded TTL cache of upstream answers, keyed by
// (name, qtype). Entries expire at the answers' own TTL (capped).
type answerCache struct {
	mu      sync.Mutex
	entries map[string]answerEntry
	max     int
	now     func() time.Time
}

type answerEntry struct {
	msg     *dns.Msg
	expires time.Time
}

func newAnswerCache(max int) *answerCache {
	return &answerCache{entries: map[string]answerEntry{}, max: max, now: time.Now}
}

func answerKey(name string, qtype uint16) string {
	return strings.ToLower(name) + "|" + dns.TypeToString[qtype]
}

func (c *answerCache) get(name string, qtype uint16) *dns.Msg {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[answerKey(name, qtype)]
	if !ok || c.now().After(e.expires) {
		return nil
	}
	return e.msg
}

func (c *answerCache) put(name string, qtype uint16, m *dns.Msg) {
	if m == nil || len(m.Answer) == 0 {
		return
	}
	ttl := uint32(300)
	for _, rr := range m.Answer {
		if rr.Header().Ttl < ttl {
			ttl = rr.Header().Ttl
		}
	}
	if ttl == 0 {
		return
	}
	if ttl > 3600 {
		ttl = 3600
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.max {
		// Crude but bounded: drop everything rather than grow.
		c.entries = map[string]answerEntry{}
	}
	c.entries[answerKey(name, qtype)] = answerEntry{msg: m, expires: c.now().Add(time.Duration(ttl) * time.Second)}
}

// assocCache records, per client source IP, the foreign domains that
// client recently resolved through us (design §2/§3). When a taken-over
// connection carries no SNI/Host, the proxy consults this cache: exactly
// one fresh candidate = dial it; zero or several = refuse (a guess that
// is wrong would silently send the user's traffic to the wrong site).
type assocCache struct {
	mu     sync.Mutex
	byIP   map[string]map[string]time.Time // srcIP -> domain -> seenAt
	window time.Duration
	maxIPs int
	now    func() time.Time
}

func newAssocCache(window time.Duration, maxIPs int) *assocCache {
	return &assocCache{byIP: map[string]map[string]time.Time{}, window: window, maxIPs: maxIPs, now: time.Now}
}

// Record notes that srcIP just resolved foreign domain name.
func (c *assocCache) Record(srcIP net.IP, name string) {
	if srcIP == nil {
		return
	}
	name = normalizeDomain(name)
	if name == "" {
		return
	}
	key := srcIP.String()
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.byIP[key]
	if !ok {
		if len(c.byIP) >= c.maxIPs {
			c.pruneLocked()
			if len(c.byIP) >= c.maxIPs {
				return // full of fresh entries; drop rather than grow
			}
		}
		m = map[string]time.Time{}
		c.byIP[key] = m
	}
	m[name] = c.now()
}

// Lookup returns the candidate domains for srcIP inside the window.
// unique is true only when exactly one candidate exists.
func (c *assocCache) Lookup(srcIP net.IP) (domain string, unique bool) {
	if srcIP == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.byIP[srcIP.String()]
	if !ok {
		return "", false
	}
	cutoff := c.now().Add(-c.window)
	var fresh []string
	for d, t := range m {
		if t.After(cutoff) {
			fresh = append(fresh, d)
		} else {
			delete(m, d)
		}
	}
	if len(fresh) == 1 {
		return fresh[0], true
	}
	return "", false
}

func (c *assocCache) pruneLocked() {
	cutoff := c.now().Add(-c.window)
	for ip, m := range c.byIP {
		for d, t := range m {
			if !t.After(cutoff) {
				delete(m, d)
			}
		}
		if len(m) == 0 {
			delete(c.byIP, ip)
		}
	}
}
