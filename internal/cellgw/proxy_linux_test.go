//go:build linux

package cellgw

import (
	"errors"
	"net"
	"syscall"
	"testing"
)

// TestOriginalDstPortUsesIPLevelSockopt pins the v0.25.10 audit find:
// originalDstPort asked for SO_ORIGINAL_DST at the SOL_SOCKET level,
// where the option does not exist — every call failed with
// ENOPROTOOPT, so on a real node every taken-over connection died at
// the original-dst gate no matter how healthy the rest of the chain
// was. All drills stubbed originalPort, so the real syscall was never
// exercised.
//
// A plain loopback connection has no conntrack NAT entry, so the
// CORRECT behaviour here is an error — but it must be the "no entry"
// error (ENOENT from the conntrack lookup), never ENOPROTOOPT (the
// "you asked the wrong level" error). Under a real REDIRECT (netns
// drill, scripts/cellgw-netns-check.sh) the same call returns the
// original port.
func TestOriginalDstPortUsesIPLevelSockopt(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- c
		}
	}()
	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	srv := <-accepted
	defer srv.Close()

	_, err = originalDstPort(srv)
	if err == nil {
		t.Fatal("originalDstPort on a non-NAT loopback connection succeeded; want a no-conntrack-entry error")
	}
	if errors.Is(err, syscall.ENOPROTOOPT) {
		t.Fatalf("originalDstPort failed with ENOPROTOOPT (%v): SO_ORIGINAL_DST was asked at the wrong sockopt level (must be SOL_IP, not SOL_SOCKET) — on a real node this kills every taken-over connection", err)
	}
}
