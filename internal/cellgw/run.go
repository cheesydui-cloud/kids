package cellgw

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

// LoadNodeConfig reads a NodeConfig JSON file (the same document the
// panel pushes over the control channel and the daemon writes to disk).
func LoadNodeConfig(path string) (NodeConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return NodeConfig{}, err
	}
	var cfg NodeConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return NodeConfig{}, fmt.Errorf("cellgw config %s: %w", path, err)
	}
	return cfg, nil
}

// RunChild is the `nft-agent cellgw` subcommand body: load the config,
// run the service until SIGINT/SIGTERM. Exit codes: 0 clean, 1 config /
// startup error, 2 runtime error — the supervisor only needs "nonzero
// means it died", the codes are for humans reading logs.
func RunChild(configPath string) int {
	cfg, err := LoadNodeConfig(configPath)
	if err != nil {
		log.Printf("cellgw: %v", err)
		// The parsed config (and its WorkDir) is unavailable, but the
		// config file's directory is the work dir by construction —
		// record the reason there so the panel shows WHY, not just
		// "exit status 1" (audit D8, completing the v0.25.14 work).
		recordChildError(filepath.Dir(configPath), err)
		return 1
	}
	svc, err := NewService(cfg)
	if err != nil {
		log.Printf("cellgw: %v", err)
		recordChildError(cfg.WorkDir, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("cellgw: starting (profile=%s domain=%s exit=%s ruleset=%s)",
		svc.profile.Name, svc.profile.Domain, svc.profile.ExitKind, svc.sets.Version)
	if err := svc.Run(ctx); err != nil {
		log.Printf("cellgw: %v", err)
		recordChildError(cfg.WorkDir, err)
		return 2
	}
	log.Printf("cellgw: stopped")
	return 0
}

// recordChildError persists the child's fatal error into its
// status file (v0.25.14). Until now the error went only to the
// node's own log via the log.Printf above, and all the panel ever
// showed was the daemon supervisor's "exit status 2" — the reason
// itself was invisible without shell access to the node. The
// status loop cannot do this job: on a startup failure (the ports
// held by a stale child, a bad exit build) it has either not
// started yet or has already stopped, so the dying path writes
// the file itself, merging the error into whatever status the
// child last reported and marking it not-running. The write is
// atomic (tmp + rename), matching the status loop's own writes.
func recordChildError(workDir string, err error) {
	if workDir == "" || err == nil {
		return
	}
	path := filepath.Join(workDir, "status.json")
	st := Status{}
	if b, rerr := os.ReadFile(path); rerr == nil {
		_ = json.Unmarshal(b, &st)
	}
	st.Running = false
	st.LastError = err.Error()
	b, merr := json.Marshal(st)
	if merr != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, path)
	}
}
