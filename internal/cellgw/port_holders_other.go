//go:build !linux

package cellgw

// portHoldersFn is nil without /proc: holder verification is
// unavailable and the claim loops keep their previous behaviour
// (the process finders themselves return nil on these platforms,
// so in practice nothing is terminated there either).
var portHoldersFn func(port int) map[int]bool
