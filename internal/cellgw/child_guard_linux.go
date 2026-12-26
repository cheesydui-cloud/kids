//go:build linux

package cellgw

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// findStaleCellgwChildren returns the PIDs of processes that are
// recognisably a cellgw child of THIS gateway left behind by a
// previous daemon — the orphan that keeps holding the listen
// ports after an agent upgrade/restart.
//
// The command line is the gate: only a cellgw child launch
// carries a bare "cellgw" argument, so the daemon itself — which
// runs from the SAME binary file — can never match, and neither
// can any other process. Within that gate, either witness is
// enough:
//
//   - the cmdline also names this gateway's config file: only the
//     daemon starts `<exe> cellgw --config <state dir>/config.json`,
//     and the config path is unique to this node's gateway state
//     dir, whatever binary path the child was launched from; or
//   - the process executable is the agent binary the current
//     child itself runs from: /proc/<pid>/exe equals exePath, or
//     equals it once the " (deleted)" suffix the kernel appends
//     after the upgrade replaced the binary file under the
//     still-running old child is stripped (the handleUpgrade path
//     atomically renames the new binary over the old path, so a
//     surviving pre-upgrade child shows exactly that form).
//
// The current process itself is never returned. Anything else —
// above all a stranger's process that happens to hold the port —
// is never returned, and therefore never killed.
func findStaleCellgwChildren(exePath, cfgPath string) []int {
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
		if isStaleCellgwChild(pid, exePath, cfgPath) {
			out = append(out, pid)
		}
	}
	return out
}

func isStaleCellgwChild(pid int, exePath, cfgPath string) bool {
	base := "/proc/" + strconv.Itoa(pid)
	raw, err := os.ReadFile(filepath.Join(base, "cmdline"))
	if err != nil {
		return false
	}
	args := strings.Split(string(raw), "\x00")
	hasCellgw, hasCfg := false, false
	for _, a := range args {
		if a == "cellgw" {
			hasCellgw = true
		}
		if cfgPath != "" && a == cfgPath {
			hasCfg = true
		}
	}
	if !hasCellgw {
		return false // not a cellgw child launch — never ours to reap
	}
	if hasCfg {
		return true
	}
	if exePath != "" {
		if exe, err := os.Readlink(filepath.Join(base, "exe")); err == nil {
			// The kernel appends " (deleted)" when the binary file
			// was replaced after exec — exactly what the agent's
			// atomic binary upgrade does to the old daemon's (and
			// its child's) executable.
			if strings.TrimSuffix(exe, " (deleted)") == exePath {
				return true
			}
		}
	}
	return false
}
