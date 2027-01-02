package daemon

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/user"
	"strconv"

	"golang.org/x/sys/unix"
)

// ListenSocket binds a unix-domain socket at path with mode 0660 and
// (best-effort) the given group ownership. A stale file at path is
// removed first so daemon restarts after an unclean shutdown still
// succeed. groupName == "" or a missing group is non-fatal — the
// socket is still created, just with whatever default group the
// daemon's effective UID maps to.
//
// The socket must be 0660 from the moment it exists: binding first and
// chmod-ing afterwards leaves a window where the socket carries the
// process-default permissions and any local user can connect. Setting
// the umask around Listen makes the initial mode exactly 0660
// (0777 &^ 0117); the chmod stays as a belt-and-braces check.
func ListenSocket(path, groupName string) (net.Listener, error) {
	_ = os.Remove(path)

	oldUmask := unix.Umask(0o117)
	l, err := net.Listen("unix", path)
	unix.Umask(oldUmask)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o660); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("chmod socket: %w", err)
	}
	if groupName != "" {
		if g, lookupErr := user.LookupGroup(groupName); lookupErr == nil {
			gid, _ := strconv.Atoi(g.Gid)
			// Non-root tests will fail this but the socket itself is
			// fine, so it stays non-fatal — but never silent: in
			// production (root) a failed chown means the socket group
			// is wrong and the TUI may be locked out.
			if err := os.Chown(path, os.Geteuid(), gid); err != nil {
				log.Printf("daemon: chown socket %s to group %s (%d): %v", path, groupName, gid, err)
			}
		}
	}
	return l, nil
}
