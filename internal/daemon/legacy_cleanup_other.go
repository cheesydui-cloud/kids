//go:build !linux

package daemon

// Non-Linux builds never ran the gateway child (agents ship for
// Linux); there is nothing to reap.
func scanLegacyCellgwProcesses(dir string) []int { return nil }
