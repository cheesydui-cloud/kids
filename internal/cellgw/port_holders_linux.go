//go:build linux

package cellgw

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// tcpPortHolders returns the set of PIDs that actually hold a LISTEN
// socket on the given TCP port, resolved through /proc/net/tcp{,6}
// socket inodes and /proc/<pid>/fd links (audit D4). Port claiming
// uses it to verify the real occupant before terminating anything:
// resemblance alone (same binary, same directory) is not proof that
// a process holds the port, and killing a look-alike that does not
// hold it — an operator's own second sing-box, a second gateway
// instance — was the audited failure. A nil result means "could not
// determine" (caller falls back to its previous behaviour); an empty
// non-nil set means "nobody LISTENs on this port right now".
func tcpPortHolders(port int) map[int]bool {
	inodes := map[string]bool{}
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != "0A" { // 0A = LISTEN
				continue
			}
			// local_address is hexIP:hexPort.
			i := strings.LastIndex(f[1], ":")
			if i < 0 {
				continue
			}
			p, err := strconv.ParseInt(f[1][i+1:], 16, 32)
			if err != nil || int(p) != port {
				continue
			}
			inodes[f[9]] = true
		}
	}
	out := map[int]bool{}
	if len(inodes) == 0 {
		return out
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return out
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		fds, err := os.ReadDir(filepath.Join("/proc", e.Name(), "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join("/proc", e.Name(), "fd", fd.Name()))
			if err != nil || !strings.HasPrefix(target, "socket:[") {
				continue
			}
			inode := strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")
			if inodes[inode] {
				out[pid] = true
				break
			}
		}
	}
	return out
}

// portHoldersFn is the platform hook claim loops consult; nil on
// platforms without /proc (see port_holders_other.go).
var portHoldersFn = tcpPortHolders
