package cellgw

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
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
		return 1
	}
	svc, err := NewService(cfg)
	if err != nil {
		log.Printf("cellgw: %v", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("cellgw: starting (profile=%s domain=%s exit=%s ruleset=%s)",
		svc.profile.Name, svc.profile.Domain, svc.profile.ExitKind, svc.sets.Version)
	if err := svc.Run(ctx); err != nil {
		log.Printf("cellgw: %v", err)
		return 2
	}
	log.Printf("cellgw: stopped")
	return 0
}
