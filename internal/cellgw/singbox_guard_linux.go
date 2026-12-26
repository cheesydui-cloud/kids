//go:build linux

package cellgw

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// findOurSingBoxProcesses returns the PIDs of processes that are
// recognisably a sing-box started by THIS gateway — a previous
// generation's orphan above all. Two independent witnesses, either
// is enough:
//
//   - the process executable is the managed binary: /proc/<pid>/exe
//     equals binPath, or — the case the pilot node actually hit —
//     equals it once the " (deleted)" suffix the kernel appends
//     after the distributor replaced the file under the running
//     process is stripped; or the exe sits in the distributor's
//     directory under the sing-box name (a versioned sibling file).
//   - the process command line names our generated config
//     (cfgPath): only a sing-box this gateway started is ever run
//     with that file, whatever binary path it was launched from.
//
// Anything else — above all a stranger's process that happens to
// hold the port — is never returned, and therefore never killed.
func findOurSingBoxProcesses(binPath, cfgPath string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == self {
			continue
		}
		if isOurSingBoxProcess(pid, binPath, cfgPath) {
			out = append(out, pid)
		}
	}
	return out
}

func isOurSingBoxProcess(pid int, binPath, cfgPath string) bool {
	base := "/proc/" + strconv.Itoa(pid)
	if exe, err := os.Readlink(filepath.Join(base, "exe")); err == nil {
		// The kernel appends " (deleted)" when the binary file was
		// unlinked or replaced after exec — exactly what the
		// distributor's atomic rename does to the old version.
		exe = strings.TrimSuffix(exe, " (deleted)")
		if exe == binPath {
			return true
		}
		// A sibling in the distributor's own directory under the
		// sing-box name is still ours (never applied to system
		// directories: the basename must match too).
		if filepath.Base(exe) == filepath.Base(binPath) && filepath.Dir(exe) == filepath.Dir(binPath) {
			return true
		}
	}
	if cfgPath != "" {
		if raw, err := os.ReadFile(filepath.Join(base, "cmdline")); err == nil {
			for _, arg := range strings.Split(string(raw), "\x00") {
				if arg == cfgPath {
					return true
				}
			}
		}
	}
	return false
}

// terminateProcess stops pid politely first (SIGTERM, up to 2s),
// then by SIGKILL. A pid that is already gone is not an error.
func terminateProcess(pid int) {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	_ = proc.Signal(syscall.SIGTERM)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := proc.Signal(syscall.Signal(0)); err != nil {
			return // gone
		}
		// A zombie is dead for our purposes (it holds no sockets),
		// but signal 0 still succeeds on it until its parent reaps
		// it — without this check the grace period always runs out
		// when the stale process is a direct child of the caller.
		if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'Z' {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = proc.Kill()
}
