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
	// Copy on the way out (audit L2): the stored message is shared, and
	// callers stamp their own query Id onto what they return — handing
	// out the pointer let concurrent queries rewrite each other's Id.
	return e.msg.Copy()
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

// verdictCache remembers the split-horizon DECISION for an unlisted
// name (domestic vs foreign), never the upstream answer itself. Audit
// S1: Decide used to consult the raw answer cache and replay the real
// foreign answer to the phone on the second query, silently bypassing
// the gateway. The raw answers stay in answerCache, which only
// ResolveReal (takeover dialing) may read.
type verdictCache struct {
	mu      sync.Mutex
	entries map[string]verdictEntry
	max     int
	now     func() time.Time
}

type verdictEntry struct {
	isCN    bool
	expires time.Time
}

func newVerdictCache(max int) *verdictCache {
	return &verdictCache{entries: map[string]verdictEntry{}, max: max, now: time.Now}
}

func (c *verdictCache) get(name string) (isCN bool, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, hit := c.entries[strings.ToLower(name)]
	if !hit || c.now().After(e.expires) {
		return false, false
	}
	return e.isCN, true
}

func (c *verdictCache) put(name string, isCN bool, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	if ttl > 5*time.Minute {
		ttl = 5 * time.Minute
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.max {
		// Bounded like the answer cache: drop expired first, then all.
		now := c.now()
		for k, e := range c.entries {
			if now.After(e.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.max {
			c.entries = map[string]verdictEntry{}
		}
	}
	c.entries[strings.ToLower(name)] = verdictEntry{isCN: isCN, expires: c.now().Add(ttl)}
}

// verdictTTL derives a decision TTL from an upstream answer: the
// smallest answer TTL, floored at 30s (a 0/negative TTL upstream answer
// should not make every query re-resolve) and capped by put().
func verdictTTL(m *dns.Msg) time.Duration {
	ttl := uint32(300)
	for _, rr := range m.Answer {
		if h := rr.Header(); h.Ttl < ttl {
			ttl = h.Ttl
		}
	}
	if ttl < 30 {
		ttl = 30
	}
	return time.Duration(ttl) * time.Second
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
