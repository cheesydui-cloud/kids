package cellgw

import (
	"fmt"
	"net"
	"sort"
	"strings"
)

// This file renders the nftables ruleset for the gateway and checks it
// against the machine's existing forwarding rules before anything is
// applied (design §3/§9: conflicts are reported, never silently
// overridden). The rules live in their own table `inet cellgw`, apart
// from the forwarding table `inet nft_forward`, so the gateway can be
// torn down without touching the node's forwarding business.
//
// Rule intent (design §3):
//  1. whitelisted sources may reach the DoT port (853);
//  2. TCP from whitelisted sources addressed to the gateway's own IP is
//     REDIRECTed to the takeover listener (all ports — the proxy reads
//     the original destination port from SO_ORIGINAL_DST);
//  3. UDP addressed to the gateway itself is dropped (QUIC falls back
//     to TCP instead of bypassing the gateway);
//  4. everything else to 853 / the takeover port is dropped.

const CellgwTable = "cellgw"

// takeoverPort parses the port out of the profile's TakeoverAddr.
func takeoverPort(cfg ProfileConfig) (int, error) {
	_, portStr, err := net.SplitHostPort(cfg.TakeoverAddr)
	if err != nil {
		return 0, fmt.Errorf("takeover_addr %q: %w", cfg.TakeoverAddr, err)
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil || port <= 0 || port > 65535 {
		return 0, fmt.Errorf("takeover_addr %q: bad port", cfg.TakeoverAddr)
	}
	return port, nil
}

func dotPort(cfg ProfileConfig) (int, error) {
	_, portStr, err := net.SplitHostPort(cfg.DoTAddr)
	if err != nil {
		// ":853" style parses fine; a bare "853" does not.
		if cfg.DoTAddr != "" && !strings.Contains(cfg.DoTAddr, ":") {
			portStr = cfg.DoTAddr
		} else {
			return 0, fmt.Errorf("dot_addr %q: %w", cfg.DoTAddr, err)
		}
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil || port <= 0 || port > 65535 {
		return 0, fmt.Errorf("dot_addr %q: bad port", cfg.DoTAddr)
	}
	return port, nil
}

// RenderRules renders the full nftables script for one profile. The
// output is deterministic (CIDRs sorted) so tests can snapshot it.
func RenderRules(cfg ProfileConfig) (string, error) {
	cfg.withDefaults()
	if cfg.GatewayIP == "" {
		return "", fmt.Errorf("gateway_ip is empty")
	}
	tp, err := takeoverPort(cfg)
	if err != nil {
		return "", err
	}
	dp, err := dotPort(cfg)
	if err != nil {
		return "", err
	}
	cidrs := append([]string(nil), cfg.ClientCIDRs...)
	sort.Strings(cidrs)

	var b strings.Builder
	b.WriteString("# cellgw gateway rules — generated, do not edit by hand\n")
	fmt.Fprintf(&b, "table inet %s {\n", CellgwTable)
	b.WriteString("\tchain input {\n")
	b.WriteString("\t\ttype filter hook input priority -10; policy accept;\n")
	if len(cidrs) > 0 {
		set := strings.Join(cidrs, ", ")
		// (1) DoT for whitelisted sources.
		fmt.Fprintf(&b, "\t\tip saddr { %s } tcp dport %d accept\n", set, dp)
		// (4) everyone else to 853 is dropped.
		fmt.Fprintf(&b, "\t\ttcp dport %d drop\n", dp)
		// Takeover port itself: only loopback (REDIRECT lands there);
		// direct external hits are dropped.
		fmt.Fprintf(&b, "\t\tiifname \"lo\" tcp dport %d accept\n", tp)
		fmt.Fprintf(&b, "\t\ttcp dport %d drop\n", tp)
	} else {
		// No whitelist (observe-only off / disabled): close both doors.
		fmt.Fprintf(&b, "\t\ttcp dport %d drop\n", dp)
		fmt.Fprintf(&b, "\t\ttcp dport %d drop\n", tp)
	}
	// (3) QUIC addressed to the gateway itself (foreign A answers point
	// here) is dropped so clients fall back to TCP fast. Only 443 is
	// dropped: the input chain never sees DNAT-forwarded traffic, and
	// other UDP ports are left to whatever local service owns them.
	fmt.Fprintf(&b, "\t\tip daddr %s udp dport 443 drop\n", cfg.GatewayIP)
	b.WriteString("\t}\n")
	b.WriteString("\tchain prerouting {\n")
	b.WriteString("\t\ttype nat hook prerouting priority -100; policy accept;\n")
	if len(cidrs) > 0 {
		set := strings.Join(cidrs, ", ")
		// (2) all TCP from whitelisted sources to our own IP → takeover.
		fmt.Fprintf(&b, "\t\tip saddr { %s } ip daddr %s tcp dport != %d redirect to :%d\n", set, cfg.GatewayIP, tp, tp)
	}
	b.WriteString("\t}\n")
	b.WriteString("}\n")
	return b.String(), nil
}

// PortConflict describes one enable-blocking conflict.
type PortConflict struct {
	Port   int
	Reason string
}

// CheckConflicts scans the machine's existing forwarding listen ports
// (and any other reserved ports the caller knows about) for clashes
// with the gateway: a forwarding rule already listening on 853 would
// swallow DoT; one on the takeover port breaks REDIRECT landing; one
// on 80/443 does NOT block the gateway (takeover intercepts before
// DNAT in prerouting order — cellgw's nat chain runs at priority -100
// ahead of the forwarding table) but is reported as a warning because
// traffic to the gateway IP on those ports will be taken over, not
// forwarded.
//
// Returns (blocking, warnings). A non-empty blocking list means the
// gateway must not be enabled on this machine until resolved.
func CheckConflicts(cfg ProfileConfig, existingListenPorts map[int]string) (blocking []PortConflict, warnings []PortConflict) {
	cfg.withDefaults()
	dp, err := dotPort(cfg)
	if err != nil {
		return []PortConflict{{Port: 0, Reason: err.Error()}}, nil
	}
	tp, err := takeoverPort(cfg)
	if err != nil {
		return []PortConflict{{Port: 0, Reason: err.Error()}}, nil
	}
	if who, ok := existingListenPorts[dp]; ok {
		blocking = append(blocking, PortConflict{Port: dp, Reason: fmt.Sprintf("DoT port already used by %s", who)})
	}
	if who, ok := existingListenPorts[tp]; ok {
		blocking = append(blocking, PortConflict{Port: tp, Reason: fmt.Sprintf("takeover port already used by %s", who)})
	}
	for _, p := range []int{80, 443} {
		if who, ok := existingListenPorts[p]; ok {
			warnings = append(warnings, PortConflict{Port: p, Reason: fmt.Sprintf("port %d is forwarded by %s; connections to the gateway IP on this port will be taken over by cellgw, not forwarded", p, who)})
		}
	}
	if cfg.GatewayIP == "" {
		blocking = append(blocking, PortConflict{Port: 0, Reason: "gateway_ip is empty (node relay host unknown)"})
	}
	return blocking, warnings
}
