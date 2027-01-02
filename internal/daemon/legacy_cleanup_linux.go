package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// legacyProcKindForPID re-reads one live process's argv and executable
// from /proc and classifies it. It backs the pre-signal identity
// re-check (audit R3) as well as the scan.
func legacyProcKindForPID(pid int, dir string) string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || len(raw) == 0 {
		return ""
	}
	argv := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	exe, _ := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	exe = strings.TrimSuffix(exe, " (deleted)")
	return legacyProcKind(argv, exe, dir)
}

// scanLegacyCellgwProcesses walks /proc and returns the PIDs of every
// process legacyProcKind identifies as a leftover gateway process.
// Our own PID is always excluded.
func scanLegacyCellgwProcesses(dir string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		if legacyProcKindForPID(pid, dir) != "" {
			pids = append(pids, pid)
		}
	}
	return pids
}
