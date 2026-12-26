package cellgw

import (
	"bufio"
	"io"
	"net"
	"sort"
	"strings"
)

// CIDRSet is a set of IPv4 CIDRs with containment lookup, used for the
// geoip second-stage check (is this resolved IP domestic?) and for the
// client whitelist.
type CIDRSet struct {
	nets []*net.IPNet
}

func NewCIDRSet(cidrs ...string) *CIDRSet {
	s := &CIDRSet{}
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(strings.TrimSpace(c)); err == nil {
			s.nets = append(s.nets, n)
		}
	}
	s.sort()
	return s
}

// LoadCIDRSet reads one CIDR per line ('#' comments allowed). Bare IPs
// are treated as /32.
func LoadCIDRSet(r io.Reader) (*CIDRSet, error) {
	s := &CIDRSet{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.Contains(line, "/") {
			line += "/32"
		}
		if _, n, err := net.ParseCIDR(line); err == nil {
			s.nets = append(s.nets, n)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	s.sort()
	return s, nil
}

func (s *CIDRSet) sort() {
	sort.Slice(s.nets, func(i, j int) bool {
		return s.nets[i].IP.String() < s.nets[j].IP.String()
	})
}

// Contains reports whether ip is inside any CIDR in the set.
func (s *CIDRSet) Contains(ip net.IP) bool {
	if s == nil || ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	for _, n := range s.nets {
		if n.Contains(ip4) {
			return true
		}
	}
	return false
}

func (s *CIDRSet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.nets)
}

// IsBlockedTargetIP reports whether dialing this IP from the gateway is
// forbidden: loopback, RFC1918 private, link-local (incl. the cloud
// metadata address 169.254.169.254), multicast, unspecified, and the
// shared-address space. This is the SSRF guard from design §3 — a taken
// over connection must never become a springboard into the node's own
// network.
func IsBlockedTargetIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsPrivate() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// 100.64.0.0/10 CGNAT shared space — not a public target.
		if ip4[0] == 100 && ip4[1]&0xC0 == 0x40 {
			return true
		}
		// Remaining non-routable ranges (audit D8): this guard calls
		// itself an SSRF guard, so its list matches the netguard
		// baseline — 0.0.0.0/8 ("this host"), 192.0.0.0/24 (IETF
		// special), 240.0.0.0/4 (reserved, incl. the broadcast
		// host address). Two audit-D8 candidates are deliberately
		// NOT blocked: the documentation ranges (netguard does not
		// block them either; unroutable in practice) and
		// 198.18.0.0/15 — the fake-ip range common resolver setups
		// (and this project's own test sandbox) answer from, where
		// blocking it would refuse every hostname outright.
		switch {
		case ip4[0] == 0:
			return true
		case ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 0:
			return true
		case ip4[0] >= 240:
			return true
		}
	}
	return false
}
