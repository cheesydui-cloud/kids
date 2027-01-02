//go:build !linux

package daemon

// Non-Linux builds never ran the gateway child (agents ship for
// Linux); there is nothing to reap.
func scanLegacyCellgwProcesses(dir string) []int { return nil }

// legacyProcKindForPID has no /proc to re-read on non-Linux builds;
// nothing matches, mirroring the scan.
func legacyProcKindForPID(pid int, dir string) string { return "" }
