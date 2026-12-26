package cellgw

import (
	"fmt"
	"log"
	"net"
	"time"
)

// Sing-box SOCKS-port takeover (v0.25.13).
//
// The bug this fixes was a hard lockout on the pilot node: sing-box
// runs as a grandchild (daemon → cellgw child → sing-box). When the
// daemon replaces the cellgw child — every config save, every
// sing-box version switch — the child dies by SIGKILL
// (exec.CommandContext), so it never stops its own sing-box. The
// orphaned sing-box keeps holding the loopback SOCKS port 16080
// (often still happily forwarding traffic for the new generation,
// which makes it easy to miss), and every sing-box the new
// generation starts dies instantly with
//
//	FATAL start inbound/socks[in]: listen tcp 127.0.0.1:16080: bind: address already in use
//
// crash-looping forever. Stopping/starting the gateway from the
// panel did not help (Stop kills the child, never the grandchild),
// and the distributor swapping the binary file underneath the
// orphan changed nothing either.
//
// The fix runs on the sing-box START path (Service.buildExit — the
// one path every child start, config save, version switch and
// re-enable flows through): before a new sing-box is supervised,
// claimSingBoxSocks makes sure the SOCKS address is bindable. A
// holder that is recognisably OUR OWN stale sing-box (see
// findOurSingBoxProcesses) is terminated and the port waited free;
// a holder that is anything else is reported, never killed.

// singBoxClaimTimeout bounds the whole takeover: reap + wait.
const singBoxClaimTimeout = 10 * time.Second

// claimSingBoxSocks ensures addr is free to bind, reaping a stale
// sing-box of ours when one holds it. binPath/cfgPath identify
// "ours" (the managed binary and the generated config this very
// service is about to run). Returns nil once the port binds; an
// error when the deadline passes with the port still held by
// something we must not kill.
func claimSingBoxSocks(binPath, cfgPath, addr string, timeout time.Duration) error {
	return claimSocksPort(addr, timeout, func() []int {
		// Audit D4: only candidates verified to actually hold THIS
		// port may be terminated (see claimCandidates).
		return claimCandidates(addr, findOurSingBoxProcesses(binPath, cfgPath))
	})
}

// claimSocksPort is the testable core: try to bind; while the port
// is held, ask findOurs for stale processes of ours, terminate each
// once, and keep waiting until the port frees or the deadline
// passes. findOurs may be nil (platforms without process
// inspection), in which case this degrades to a bounded wait.
func claimSocksPort(addr string, timeout time.Duration, findOurs func() []int) error {
	deadline := time.Now().Add(timeout)
	terminated := map[int]bool{}
	var lastErr error
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			_ = ln.Close()
			return nil
		}
		lastErr = err
		if findOurs != nil {
			for _, pid := range findOurs() {
				if pid <= 1 || terminated[pid] {
					continue
				}
				terminated[pid] = true
				log.Printf("cellgw: sing-box socks port %s is held by stale sing-box pid %d; terminating it", addr, pid)
				terminateProcess(pid)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s 仍被占用（%v）：占用者不是本网关的 sing-box 进程，未做处理，请先在节点上查清占用进程", addr, lastErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
