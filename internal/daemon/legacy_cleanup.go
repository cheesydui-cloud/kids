package daemon

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// CleanupLegacyCellgw reaps what a pre-v0.25.24 agent may have left
// running on this node when the cellular gateway was retired:
//
//   - the gateway child process (this same binary in "cellgw" mode) and
//     the sing-box it spawned, identified strictly by executable name
//     plus a command line that references this node's cellgw state dir;
//   - the gateway's dedicated nftables table (inet cellgw) — the
//     forwarding tables/chains are never touched;
//   - the gateway state directory next to the daemon state file
//     (config, certs, sing-box payload).
//
// It is best-effort and idempotent: every step logs and continues, and
// it never fails daemon startup. It runs once from the daemon entry
// point before the daemon proper starts.
func CleanupLegacyCellgw(statePath string) {
	if statePath == "" {
		return
	}
	dir := filepath.Join(filepath.Dir(statePath), "cellgw")

	killed := reapLegacyCellgwProcesses(dir)

	// The gateway owned exactly one nftables table; deleting it by
	// name cannot affect forwarding (different table, different
	// chains). Missing table / missing nft / no permission are all
	// fine — this is a cleanup, not a gate. Both calls are bounded by
	// a timeout (audit R3): a hung nft must not stall daemon startup
	// forever.
	if _, err := exec.LookPath("nft"); err == nil {
		if err := runCleanupCommand("nft", legacyNFTTimeout, "list", "table", "inet", "cellgw"); err == nil {
			if err := runCleanupCommand("nft", legacyNFTTimeout, "delete", "table", "inet", "cellgw"); err != nil {
				log.Printf("legacy cellgw cleanup: delete nft table inet cellgw: %v", err)
			} else {
				log.Printf("legacy cellgw cleanup: removed nft table inet cellgw")
			}
		}
	}

	removedDir := false
	if _, err := os.Stat(dir); err == nil {
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("legacy cellgw cleanup: remove %s: %v", dir, err)
		} else {
			removedDir = true
		}
	}

	if killed > 0 || removedDir {
		log.Printf("legacy cellgw cleanup: reaped %d process(es), state dir removed=%v", killed, removedDir)
	}
}

// referencesDir reports whether any argv token points at dir itself
// or at a path inside it, with a path-segment boundary: a token naming
// a sibling such as dir+"2/..." does NOT count (audit R2). A
// "--flag=<path>" token is judged by its value.
func referencesDir(argv []string, dir string) bool {
	for _, tok := range argv {
		if i := strings.IndexByte(tok, '='); i >= 0 {
			tok = tok[i+1:]
		}
		if tok == dir || strings.HasPrefix(tok, dir+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// legacyProcKind classifies one process from its argv and executable
// path. dir is this node's cellgw state dir. It returns "child" for
// the gateway child process, "singbox" for the sing-box the gateway
// spawned, and "" for anything else — including every unrelated
// process, so the reaper can never shoot a stranger.
//
// Identification is deliberately conjunctive: an executable named
// nft-agent whose second argument is the retired "cellgw" mode AND
// whose command line references this node's gateway dir (audit R1:
// the mode alone also matches a second agent instance's gateway child
// on the same host), or a sing-box whose executable or config lives
// under the gateway dir. The daemon itself (argv[1] == "daemon")
// never matches.
func legacyProcKind(argv []string, exe, dir string) string {
	if len(argv) == 0 {
		return ""
	}
	base := filepath.Base(exe)
	joined := strings.Join(argv, "\x00")
	if base == "nft-agent" && len(argv) >= 2 && argv[1] == "cellgw" && referencesDir(argv, dir) {
		return "child"
	}
	if base == "nft-agent" && strings.Contains(joined, filepath.Join(dir, "config.json")) {
		return "child"
	}
	if strings.HasPrefix(exe, dir+string(os.PathSeparator)) {
		// Anything executed out of the gateway dir is gateway payload
		// (the distributed sing-box binary lives there).
		return "singbox"
	}
	if base == "sing-box" && referencesDir(argv, dir) {
		return "singbox"
	}
	return ""
}

// legacyNFTTimeout bounds each nft invocation during cleanup (audit
// R3) so a hung nft binary cannot stall daemon startup indefinitely.
var legacyNFTTimeout = 5 * time.Second

// runCleanupCommand runs one cleanup helper command under a timeout.
func runCleanupCommand(name string, timeout time.Duration, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Run()
}

// signalLegacyProcesses sends sig to each pid only after re-reading
// that pid's current identity (audit R3): a pid collected by an
// earlier scan may have exited and been reused by an unrelated process
// in the meantime, and signalling on the stale scan alone would shoot
// the stranger. Returns how many processes were actually signalled.
func signalLegacyProcesses(dir string, pids []int, sig syscall.Signal) int {
	sent := 0
	for _, pid := range pids {
		if legacyProcKindForPID(pid, dir) == "" {
			continue
		}
		if err := syscall.Kill(pid, sig); err == nil {
			sent++
		}
	}
	return sent
}

// reapLegacyCellgwProcesses terminates every process legacyProcKind
// identifies as ours: SIGTERM first, a short grace period, then
// SIGKILL for survivors. Returns how many processes were signalled.
func reapLegacyCellgwProcesses(dir string) int {
	pids := scanLegacyCellgwProcesses(dir)
	if len(pids) == 0 {
		return 0
	}
	sent := signalLegacyProcesses(dir, pids, syscall.SIGTERM)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(scanLegacyCellgwProcesses(dir)) == 0 {
			return sent
		}
		time.Sleep(100 * time.Millisecond)
	}
	sent += signalLegacyProcesses(dir, scanLegacyCellgwProcesses(dir), syscall.SIGKILL)
	return sent
}
