package daemon

import (
	"fmt"
	"sort"

	"nft/internal/nft"
)

// MergedRuleset flattens all owner segments into a single ruleset suitable
// for nft.Apply. Owners are sorted by name so the output is deterministic
// across runs — nft.Apply diffs against the kernel and a flapping order
// would cause unnecessary replace cycles.
//
// A (proto, src_port) collision either within one owner or across owners
// is rejected with an error that names the port and the colliding owners,
// so the rejected client can surface a clear message to the user.
func MergedRuleset(owners OwnerRuleset) ([]nft.Rule, error) {
	names := make([]string, 0, len(owners))
	for name := range owners {
		names = append(names, name)
	}
	sort.Strings(names)

	type holder struct {
		owner string
		rule  nft.Rule
	}
	// src_port → holders. Conflict detection uses the same overlap
	// semantics as the free-port picker (audit C4): two rules clash
	// when their protocols overlap — equal, or either is "tcp+udp".
	// The pre-fix literal (proto, port) key let tcp/10001 and
	// tcp+udp/10001 both through to a kernel-level failure.
	byPort := make(map[int][]holder)
	merged := make([]nft.Rule, 0)

	for _, name := range names {
		for _, r := range owners[name] {
			for _, prev := range byPort[r.SrcPort] {
				if prev.rule.Proto == r.Proto || prev.rule.Proto == "tcp+udp" || r.Proto == "tcp+udp" {
					return nil, fmt.Errorf(
						"port %s/%d already claimed by owner %q (rule %q); rejecting owner %q (rule %q)",
						r.Proto, r.SrcPort, prev.owner, prev.rule.ID, name, r.ID,
					)
				}
			}
			byPort[r.SrcPort] = append(byPort[r.SrcPort], holder{owner: name, rule: r})
			merged = append(merged, r)
		}
	}
	return merged, nil
}
