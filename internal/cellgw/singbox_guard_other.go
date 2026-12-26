//go:build !linux

package cellgw

import "os"

// findOurSingBoxProcesses has no /proc to inspect off Linux: report
// nothing. claimSocksPort then degrades to a bounded wait for the
// port to free on its own — the gateway only ships on Linux, this
// exists so the package still builds elsewhere.
func findOurSingBoxProcesses(binPath, cfgPath string) []int { return nil }

// terminateProcess is the plain-kill fallback off Linux.
func terminateProcess(pid int) {
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
}
