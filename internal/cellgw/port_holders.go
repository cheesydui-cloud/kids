package cellgw

import (
	"net"
	"strconv"
)

// claimCandidates filters look-alike candidate PIDs down to the ones
// verified to actually hold the port (audit D4). When holder
// verification is unavailable (portHoldersFn nil, non-Linux), the
// candidates pass through unchanged — the finders themselves are
// inert there. When verification works, a candidate that does not
// hold the port is never terminated: it may be the operator's own
// second sing-box or a second gateway instance that merely resembles
// ours.
// claimCandidatesAny is claimCandidates over several addresses: a
// candidate holding ANY of them passes (a stale gateway child holds
// all of its gateway's listen ports at once).
func claimCandidatesAny(addrs []string, candidates []int) []int {
	if portHoldersFn == nil || len(candidates) == 0 {
		return candidates
	}
	holders := map[int]bool{}
	any := false
	for _, addr := range addrs {
		_, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			continue
		}
		if h := portHoldersFn(port); h != nil {
			any = true
			for pid := range h {
				holders[pid] = true
			}
		}
	}
	if !any {
		return candidates
	}
	out := candidates[:0]
	for _, pid := range candidates {
		if holders[pid] {
			out = append(out, pid)
		}
	}
	return out
}

func claimCandidates(addr string, candidates []int) []int {
	if portHoldersFn == nil || len(candidates) == 0 {
		return candidates
	}
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return candidates
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return candidates
	}
	holders := portHoldersFn(port)
	if holders == nil {
		return candidates
	}
	out := candidates[:0]
	for _, pid := range candidates {
		if holders[pid] {
			out = append(out, pid)
		}
	}
	return out
}
