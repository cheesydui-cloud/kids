//go:build !linux

package cellgw

import (
	"fmt"
	"net"
)

// originalDstPort is Linux-only (SO_ORIGINAL_DST). Non-Linux builds are
// for development/tests, where the takeover listener is fed by a plain
// dial and the port is taken from the local address instead.
func originalDstPort(conn net.Conn) (int, error) {
	if ta, ok := conn.LocalAddr().(*net.TCPAddr); ok && ta.Port > 0 {
		return ta.Port, nil
	}
	return 0, fmt.Errorf("SO_ORIGINAL_DST unsupported on this platform")
}
