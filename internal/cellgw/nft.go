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
//     the original destination port from SO_ORIGINAL_DST) EXCEPT the
//     protected set: the DoT port, the takeover port itself, and the
//     operator's ProtectedPorts (default: SSH 22 — v0.25.12: the
//     redirect used to swallow 22 as well, and SSH is a
//     server-speaks-first protocol, so the proxied connection died
//     before its handshake and locked the operator out of the node);
//  3. UDP addressed to the gateway itself is dropped (QUIC falls back
//     to TCP instead of bypassing the gateway);
//  4. everything else to 853 / the takeover port is dropped.
//
// Two audit-driven subtleties (v0.25.0 audit S2/M1/M2):
//   - The REDIRECT rule must EXCLUDE the DoT port (and the takeover
//     port itself): v0.25.0 redirected 853 as well, so DoT packets were
//     hijacked into the takeover listener and then dropped by the
//     input chain — the gateway killed its own DNS.
//   - Redirected packets reach the input chain with iifname still set
//     to the physical NIC, so "iifname lo" cannot recognise them. The
//     prerouting rule stamps a conntrack mark (TakeoverMark) on every
//     redirected connection and the input chain accepts the takeover
//     port by that mark; direct external hits carry no mark and are
//     dropped.
//   - The prerouting chain runs at priority -110 (dstnat − 10),
//     strictly BEFORE the forwarding table's dstnat chain (audit M1:
//     at the same priority the order would be registration order,
//     i.e. luck).

const CellgwTable = "cellgw"

// TakeoverMark is the fwmark/ct-mark stamped on redirected takeover
// connections. The value is chosen disjoint from kids' own marks:
// legacy per-port marks are ≤ 0xFFFF and group-shaping marks are
// 0x10000|groupID (≤ 0x1FFFF) — see internal/nft.GroupShapeMark.
const TakeoverMark = "0xce110000"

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
		return "", fmt.Errorf("网关公网 IP 为空（节点对外地址未知，无法生成接管规则）")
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

	observe := cfg.ObserveOnly
	set := strings.Join(cidrs, ", ")

	var b strings.Builder
	b.WriteString("# cellgw gateway rules — generated, do not edit by hand\n")
	fmt.Fprintf(&b, "table inet %s {\n", CellgwTable)
	b.WriteString("\tchain input {\n")
	b.WriteString("\t\ttype filter hook input priority -10; policy accept;\n")
	// (1) The DoT door. Observe mode deliberately opens it to every
	// source so the cold-start segment collection (design §6) can see
	// the phone at all — audit M2: v0.25.0 rendered a blanket drop here
	// whenever the whitelist was empty, observe mode included, so the
	// observation flow could never observe anything. The exposure is
	// the documented price of observation and the panel card says so.
	switch {
	case observe:
		fmt.Fprintf(&b, "\t\ttcp dport %d accept\n", dp)
	case len(cidrs) > 0:
		fmt.Fprintf(&b, "\t\tip saddr { %s } tcp dport %d accept\n", set, dp)
		fmt.Fprintf(&b, "\t\ttcp dport %d drop\n", dp)
	default:
		// No whitelist and not observing: close the door.
		fmt.Fprintf(&b, "\t\ttcp dport %d drop\n", dp)
	}
	// The takeover door: only connections the prerouting chain marked
	// (i.e. genuinely REDIRECTed ones) and loopback may land here;
	// direct external hits on the takeover port are dropped. This
	// replaces the old iifname "lo" test, which redirected packets
	// never satisfy (audit S2).
	fmt.Fprintf(&b, "\t\tct mark %s tcp dport %d accept\n", TakeoverMark, tp)
	fmt.Fprintf(&b, "\t\tiifname \"lo\" tcp dport %d accept\n", tp)
	fmt.Fprintf(&b, "\t\ttcp dport %d drop\n", tp)
	// (3) QUIC addressed to the gateway itself (foreign A answers point
	// here) is dropped so clients fall back to TCP fast. Only 443 is
	// dropped: the input chain never sees DNAT-forwarded traffic, and
	// other UDP ports are left to whatever local service owns them.
	fmt.Fprintf(&b, "\t\tip daddr %s udp dport 443 drop\n", cfg.GatewayIP)
	b.WriteString("\t}\n")
	b.WriteString("\tchain prerouting {\n")
	// Priority -110 = dstnat(-100) − 10: strictly before the
	// forwarding table's dstnat chain (audit M1 — at equal priority
	// the execution order would be registration order, i.e. luck). A
	// plain integer is used so the syntax is valid on every nft
	// version, no named-priority arithmetic involved.
	b.WriteString("\t\ttype nat hook prerouting priority -110; policy accept;\n")
	// (2) TCP to our own IP → takeover, EXCLUDING the DoT port, the
	// takeover port itself (audit S2: v0.25.0 excluded only the
	// takeover port, so DoT traffic was redirected into the takeover
	// listener and died there) and the protected set (v0.25.12: SSH
	// and any other node service the operator lists — those packets
	// must reach their own listener untouched). The ct mark lets the
	// input chain recognise the redirected flow.
	exclSet := map[int]bool{dp: true, tp: true}
	for _, n := range cfg.EffectiveProtectedPorts() {
		exclSet[n] = true
	}
	excl := make([]int, 0, len(exclSet))
	for n := range exclSet {
		excl = append(excl, n)
	}
	sort.Ints(excl)
	exclStr := make([]string, len(excl))
	for i, p := range excl {
		exclStr[i] = fmt.Sprintf("%d", p)
	}
	switch {
	case observe:
		fmt.Fprintf(&b, "\t\tip daddr %s tcp dport != { %s } meta mark set %s ct mark set meta mark redirect to :%d\n",
			cfg.GatewayIP, strings.Join(exclStr, ", "), TakeoverMark, tp)
	case len(cidrs) > 0:
		fmt.Fprintf(&b, "\t\tip saddr { %s } ip daddr %s tcp dport != { %s } meta mark set %s ct mark set meta mark redirect to :%d\n",
			set, cfg.GatewayIP, strings.Join(exclStr, ", "), TakeoverMark, tp)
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
// on 80/443 does NOT block the gateway but is reported as a warning
// because traffic to the gateway IP on those ports will be taken over,
// not forwarded. The ordering behind that warning is real, not
// asserted: cellgw's prerouting chain runs at priority -110
// (dstnat − 10), strictly before the forwarding table's dstnat chain,
// so for a whitelisted (or, in observe mode, any) source the takeover
// redirect wins over a forwarding DNAT to the same destination
// (audit M1).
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
		blocking = append(blocking, PortConflict{Port: 0, Reason: "网关公网 IP 为空（节点对外地址未知）"})
	}
	return blocking, warnings
}
