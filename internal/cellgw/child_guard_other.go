//go:build !linux

package cellgw

// findStaleCellgwChildren has no /proc to inspect off Linux:
// report nothing. claimPorts then degrades to a bounded wait for
// the ports to free on their own — the gateway only ships on
// Linux, this exists so the package still builds elsewhere.
func findStaleCellgwChildren(exePath, cfgPath string) []int { return nil }
