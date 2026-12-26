// Package netguard is the single shared destination guard for every
// user-supplied target the system dials or forwards to (rule exits, probes,
// and any future destination a less-trusted user can name).
//
// One implementation, used at every layer — panel save-time validation,
// rule materialization, the agent's resolver re-check and the agent's
// apply path — so the layers cannot drift into different policies (the
// pre-v0.25.15 state had three partial guards and one wide-open path).
//
// Policy is tiered by who created the target:
//
//   - TierUser (a regular user's rule exit / any probe): public targets
//     only. Loopback, RFC1918/ULA private, link-local (incl. the cloud
//     metadata address 169.254.169.254), CGNAT, multicast, unspecified
//     and the 0.0.0.0/8 "this host" range are all refused.
//   - TierAdmin (an admin-created rule exit): private and CGNAT targets
//     are allowed (an operator may legitimately forward into their own
//     LAN), but loopback, link-local (incl. metadata), multicast,
//     unspecified and 0.0.0.0/8 stay refused for everyone — no tier may
//     turn a node into a loopback/metadata proxy.
//
// Hostname checks resolve the name and validate EVERY answer: a single
// blocked answer refuses the whole name, and a resolution failure is an
// error (fail-closed), never a pass. Callers that consume the result
// must dial one of the returned IPs rather than re-resolving, so the
// checked set is the dialed set.
package netguard

import (
	"context"
	"fmt"
	"net"
)

// Tier selects the destination policy for a target.
type Tier int

const (
	// TierUser is the strict tier: public targets only.
	TierUser Tier = iota
	// TierAdmin additionally allows private / shared (CGNAT) targets.
	TierAdmin
)

// TierForRole maps a users.role value onto a guard tier. Anything that
// is not exactly "admin" gets the strict tier.
func TierForRole(role string) Tier {
	if role == "admin" {
		return TierAdmin
	}
	return TierUser
}

// blockedForAll are refused for every tier: loopback, link-local
// (incl. 169.254.169.254 metadata), multicast, unspecified, broadcast
// and 0.0.0.0/8.
var blockedForAll = []string{
	"0.0.0.0/8",          // "this host on this network"
	"127.0.0.0/8",        // loopback
	"169.254.0.0/16",     // link-local, incl. cloud metadata
	"224.0.0.0/4",        // multicast
	"255.255.255.255/32", // broadcast
	"::/128",             // unspecified
	"::1/128",            // loopback
	"fe80::/10",          // link-local
	"ff00::/8",           // multicast
}

// blockedForUser are additionally refused for TierUser.
var blockedForUser = []string{
	"10.0.0.0/8",     // RFC1918
	"172.16.0.0/12",  // RFC1918
	"192.168.0.0/16", // RFC1918
	"100.64.0.0/10",  // CGNAT shared address space
	"fc00::/7",       // IPv6 unique-local
}

func parseNets(cidrs []string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err == nil {
			out = append(out, n)
		}
	}
	return out
}

var (
	netsAll  = parseNets(blockedForAll)
	netsUser = parseNets(blockedForUser)
)

func inAny(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// CheckIP reports whether ip may be used as a target under tier.
// A nil error means allowed.
func CheckIP(ip net.IP, tier Tier) error {
	if ip == nil {
		return fmt.Errorf("目标地址为空")
	}
	if inAny(ip, netsAll) {
		return fmt.Errorf("目标地址 %s 属于回环/链路本地/元数据等保留段，禁止作为转发目标", ip)
	}
	if tier == TierUser && inAny(ip, netsUser) {
		return fmt.Errorf("目标地址 %s 属于内网段，普通用户不能作为转发目标", ip)
	}
	return nil
}

// CheckIPs validates a whole resolution result set: any single blocked
// answer refuses the set (a name that answers both public and private
// addresses is a rebinding shape, not a usable target).
func CheckIPs(ips []net.IP, tier Tier) error {
	if len(ips) == 0 {
		return fmt.Errorf("目标没有解析结果")
	}
	for _, ip := range ips {
		if err := CheckIP(ip, tier); err != nil {
			return err
		}
	}
	return nil
}

// LookupFunc resolves a hostname to all of its addresses.
type LookupFunc func(ctx context.Context, host string) ([]net.IP, error)

// CheckHost validates host under tier and returns the validated address
// set. A literal IP is checked directly. A hostname is resolved via
// lookup and EVERY answer is checked; resolution failure or an empty
// answer is an error (fail-closed). Callers should dial one of the
// returned IPs instead of re-resolving the name.
func CheckHost(ctx context.Context, host string, tier Tier, lookup LookupFunc) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if err := CheckIP(ip, tier); err != nil {
			return nil, err
		}
		return []net.IP{ip}, nil
	}
	if lookup == nil {
		return nil, fmt.Errorf("目标 %q 无法解析", host)
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("目标 %q 解析失败: %v", host, err)
	}
	if err := CheckIPs(ips, tier); err != nil {
		return nil, fmt.Errorf("目标 %q: %v", host, err)
	}
	return ips, nil
}
