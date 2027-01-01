package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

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
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		argv := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		exe, _ := os.Readlink(filepath.Join("/proc", e.Name(), "exe"))
		exe = strings.TrimSuffix(exe, " (deleted)")
		if legacyProcKind(argv, exe, dir) != "" {
			pids = append(pids, pid)
		}
	}
	return pids
}
