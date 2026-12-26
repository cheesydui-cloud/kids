package cellgw

import (
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Listener-port takeover at child start (v0.25.14).
//
// The failure this fixes was the child-level twin of the sing-box
// orphan bug v0.25.13 fixed one level down: a cellgw child that
// outlives its daemon. The manager's generation swap (v0.25.13)
// joins the outgoing child — but only within one daemon lifetime.
// When the DAEMON itself restarts (agent upgrade via binary replace
// + service restart, a manual agent restart, a second agent started
// by hand), a child launched by the previous daemon can survive
// with no supervisor at all: the new daemon has no handle on it,
// and the orphan keeps holding the gateway's listen ports (:853
// DoT, the takeover port) and keeps writing the shared status
// file, so the panel looks half-alive while EVERY child the new
// daemon starts dies in StartServers with
//
//	cellgw: start dns: cellgw: DoT listen :853: listen tcp :853: bind: address already in use
//
// (RunChild exit code 2), restart-looping forever — verified
// locally against the real binary: two children, one port set,
// the younger exits 2 with exactly that line, indefinitely.
//
// The fix mirrors the sing-box SOCKS takeover: before binding,
// the child claims its own listener ports. A holder that is
// recognisably THIS gateway's stale child (see
// findStaleCellgwChildren) is terminated and the ports waited
// free; a holder that is anything else fails the start with the
// reason, never a kill. Every child start flows through
// Service.Run — first enable, config save, daemon restart — so
// the takeover is automatic: after an upgrade, the next config
// save (or gateway re-enable) reaps the orphan and the gateway
// heals itself, no operator action on the node.

// childClaimTimeout bounds the whole listener takeover: reap + wait.
var childClaimTimeout = 10 * time.Second

// portClaim is one listener the child is about to bind.
type portClaim struct {
	network string // "tcp" or "udp"
	addr    string
	label   string // operator-facing name for errors ("DoT", "接管", …)
}

// listenerClaims lists every listener Service.Run binds, in the
// profile's own addresses: DoT (TCP), the takeover port (TCP) and,
// when configured, the plain-DNS pair (UDP+TCP).
func (s *Service) listenerClaims() []portClaim {
	out := []portClaim{
		{network: "tcp", addr: s.profile.DoTAddr, label: "DoT"},
		{network: "tcp", addr: s.profile.TakeoverAddr, label: "接管"},
	}
	if s.profile.PlainDNSAddr != "" {
		out = append(out,
			portClaim{network: "udp", addr: s.profile.PlainDNSAddr, label: "明文 DNS"},
			portClaim{network: "tcp", addr: s.profile.PlainDNSAddr, label: "明文 DNS"})
	}
	return out
}

// claimListenerPorts makes sure every listener this child is about
// to bind is free, reaping a stale previous child of this gateway
// when one holds them.
func (s *Service) claimListenerPorts() error {
	cfgPath := filepath.Join(s.cfg.WorkDir, "config.json")
	exe, _ := os.Executable()
	claims := s.listenerClaims()
	addrs := make([]string, 0, len(claims))
	for _, c := range claims {
		addrs = append(addrs, c.addr)
	}
	return claimPorts(claims, childClaimTimeout, func() []int {
		// Audit D4: only candidates verified to actually hold one
		// of this gateway's listen ports may be terminated.
		return claimCandidatesAny(addrs, findStaleCellgwChildren(exe, cfgPath))
	}, terminateProcess)
}

// claimPorts is the testable core (same shape as claimSocksPort):
// probe-bind every claim; while any is held, ask findStale for
// stale children of ours, terminate each once, and keep waiting
// until all ports bind or the deadline passes. findStale may be
// nil (platforms without process inspection), degrading this to a
// bounded wait. The final error names the port that stayed held.
func claimPorts(claims []portClaim, timeout time.Duration, findStale func() []int, terminate func(int)) error {
	deadline := time.Now().Add(timeout)
	terminated := map[int]bool{}
	var held *portClaim
	var lastErr error
	for {
		held, lastErr = firstHeldClaim(claims)
		if held == nil {
			return nil
		}
		if findStale != nil {
			for _, pid := range findStale() {
				if pid <= 1 || terminated[pid] {
					continue
				}
				terminated[pid] = true
				log.Printf("cellgw: %s port %s is held by stale cellgw child pid %d; terminating it", held.label, held.addr, pid)
				terminate(pid)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("网关%s监听 %s 仍被占用（%v）：占用者不是本网关的旧子进程，未做处理，请先在节点上查清占用进程", held.label, held.addr, lastErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// firstHeldClaim probe-binds every claim and returns the first one
// that does not bind (with the bind error), or nil when all bind.
// Probe listeners are closed before returning.
func firstHeldClaim(claims []portClaim) (*portClaim, error) {
	var closers []func() error
	closeAll := func() {
		for _, c := range closers {
			_ = c()
		}
	}
	for i := range claims {
		c := &claims[i]
		if c.network == "udp" {
			pc, err := net.ListenPacket("udp", c.addr)
			if err != nil {
				closeAll()
				return c, err
			}
			closers = append(closers, pc.Close)
			continue
		}
		ln, err := net.Listen("tcp", c.addr)
		if err != nil {
			closeAll()
			return c, err
		}
		closers = append(closers, ln.Close)
	}
	closeAll()
	return nil, nil
}
