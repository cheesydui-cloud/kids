package server

import "net/netip"

// nonPublicV4Prefixes are the IPv4 ranges that can never be a node's
// public egress identity: RFC1918 private space, loopback, link-local,
// CGNAT shared space, benchmarking, multicast and the reserved block.
// An agent behind NAT probes its default-route local source address,
// which lands in one of these ranges (nb.ix reported 172.16.2.29);
// treating that as the node's egress — worse, as the address a whitelist
// should name — is flat wrong, so every egress consumer filters through
// publicIPv4.
var nonPublicV4Prefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // "this network" / unspecified
	netip.MustParsePrefix("10.0.0.0/8"),    // RFC1918
	netip.MustParsePrefix("100.64.0.0/10"), // RFC6598 CGNAT shared space
	netip.MustParsePrefix("127.0.0.0/8"),   // loopback
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),  // RFC1918
	netip.MustParsePrefix("192.168.0.0/16"), // RFC1918
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("224.0.0.0/4"),    // multicast
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved (incl. broadcast)
}

// publicIPv4 reports whether s is a globally routable IPv4 address — the
// only kind of value allowed to act as a node's egress identity (stored
// probed/observed egress, effective egress, whitelist address). Anything
// else (private, loopback, link-local, CGNAT, multicast, reserved,
// unparseable, IPv6, empty) is not public.
func publicIPv4(s string) bool {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return false
	}
	for _, p := range nonPublicV4Prefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
