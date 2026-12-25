//go:build linux

package cellgw

import (
	"encoding/binary"
	"fmt"
	"net"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// soOriginalDst is SO_ORIGINAL_DST from linux/netfilter_ipv4.h.
const soOriginalDst = 80

// originalDstPort recovers the destination port a REDIRECTed connection
// was originally addressed to, via SO_ORIGINAL_DST.
func originalDstPort(conn net.Conn) (int, error) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return 0, fmt.Errorf("not a tcp connection")
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var port int
	var opErr error
	ctrlErr := raw.Control(func(fd uintptr) {
		var sa unix.RawSockaddrInet4
		l := uint32(unsafe.Sizeof(sa))
		_, _, errno := syscall.Syscall6(syscall.SYS_GETSOCKOPT,
			fd, syscall.SOL_SOCKET, soOriginalDst,
			uintptr(unsafe.Pointer(&sa)), uintptr(unsafe.Pointer(&l)), 0)
		if errno != 0 {
			opErr = errno
			return
		}
		port = int(binary.BigEndian.Uint16((*[2]byte)(unsafe.Pointer(&sa.Port))[:]))
	})
	if ctrlErr != nil {
		return 0, ctrlErr
	}
	if opErr != nil {
		return 0, opErr
	}
	if port == 0 {
		return 0, fmt.Errorf("SO_ORIGINAL_DST returned port 0")
	}
	return port, nil
}
