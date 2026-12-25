package cellgw

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// This file is the apply half of nft.go: it takes the rendered
// `inet cellgw` table and actually installs it on the node, through the
// same `nft -f -` mechanism the forwarding data plane uses
// (internal/nft.Apply). Every failure is returned to the caller — the
// daemon records it in the status the panel shows; nothing here fails
// silently (design §9: conflicts and environment problems are reported,
// never overridden).
//
// Real-machine verification (root + netns, REDIRECT coexisting with
// the forwarding table) is deliberately NOT done in this package's
// tests: they drive a fake runner and assert the command sequence.
// The pilot-node drill remains a deployment step.

// NftRunner feeds one nft script to the kernel. Abstracted so tests
// can assert the exact sequence without touching a real netns.
type NftRunner interface {
	RunScript(script string) error
}

// ExecNftRunner is the production NftRunner: `nft -f -` with the
// script on stdin, stderr captured into the error.
type ExecNftRunner struct{}

func (ExecNftRunner) RunScript(script string) error {
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nft -f -: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// NftApplier installs and removes the cellgw table. The environment
// probes are fields so tests can simulate a non-root agent or a
// missing nft binary.
type NftApplier struct {
	Runner        NftRunner
	IsRoot        func() bool
	NftAvailable  func() bool
	TableExistsFn func() (bool, error)
}

// NewNftApplier returns the production applier (real exec, real
// euid / PATH probes).
func NewNftApplier() *NftApplier {
	return &NftApplier{
		Runner:       ExecNftRunner{},
		IsRoot:       func() bool { return os.Geteuid() == 0 },
		NftAvailable: func() bool { _, err := exec.LookPath("nft"); return err == nil },
	}
}

// checkEnv verifies the two hard environment requirements before any
// command runs, so the panel can show "needs root" / "nft missing"
// instead of a raw nft failure.
func (a *NftApplier) checkEnv() error {
	if a.IsRoot != nil && !a.IsRoot() {
		return fmt.Errorf("cellgw nft: 需要 root 权限才能应用 nftables 规则（当前 euid=%d），请以 root 运行 nft-agent", os.Geteuid())
	}
	if a.NftAvailable != nil && !a.NftAvailable() {
		return fmt.Errorf("cellgw nft: 未找到 nft 命令，无法应用 nftables 规则")
	}
	if a.Runner == nil {
		return fmt.Errorf("cellgw nft: runner 未配置")
	}
	return nil
}

// Apply installs the gateway table for cfg. existing maps listen
// ports already used on the node (forwarding rules etc.) to a short
// owner description, for the pre-flight conflict scan: any blocking
// conflict aborts before a single command runs. Warnings (80/443
// forwarded) are returned alongside success — the table is still
// applied. Re-applying is idempotent: the script recreates the table
// (add + delete + define), mirroring internal/nft.Apply.
func (a *NftApplier) Apply(cfg ProfileConfig, existing map[int]string) (warnings []PortConflict, err error) {
	blocking, warnings := CheckConflicts(cfg, existing)
	if len(blocking) > 0 {
		parts := make([]string, 0, len(blocking))
		for _, c := range blocking {
			parts = append(parts, c.Reason)
		}
		return warnings, fmt.Errorf("cellgw nft: 冲突扫描未通过: %s", strings.Join(parts, "; "))
	}
	if err := a.checkEnv(); err != nil {
		return warnings, err
	}
	rendered, err := RenderRules(cfg)
	if err != nil {
		return warnings, err
	}
	var script strings.Builder
	// Recreate-from-scratch prelude (same trick as internal/nft.Apply):
	// add succeeds whether or not the table exists, delete then drops
	// whatever was there, and the rendered definition builds it fresh.
	fmt.Fprintf(&script, "add table inet %s\n", CellgwTable)
	fmt.Fprintf(&script, "delete table inet %s\n", CellgwTable)
	script.WriteString(rendered)
	if err := a.Runner.RunScript(script.String()); err != nil {
		return warnings, fmt.Errorf("cellgw nft: 应用规则失败: %w", err)
	}
	return warnings, nil
}

// TableExists reports whether the cellgw table is actually present in
// the kernel right now. The daemon uses it to reconcile its in-memory
// "applied" flag with reality after an agent restart (audit M6: the
// flag used to reset to false on restart, so a later Stop skipped the
// delete and the table leaked forever). TableExistsFn is injectable
// for tests; the production probe runs `nft list table`.
func (a *NftApplier) TableExists() (bool, error) {
	if a.TableExistsFn != nil {
		return a.TableExistsFn()
	}
	if _, isExec := a.Runner.(ExecNftRunner); !isExec {
		// A fake runner (tests) has no kernel to ask; report "unknown"
		// as (false, nil) so callers simply skip reconciliation.
		return false, nil
	}
	cmd := exec.Command("nft", "list", "table", "inet", CellgwTable)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "No such file or directory") ||
			strings.Contains(string(out), "does not exist") {
			return false, nil
		}
		return false, fmt.Errorf("nft list table inet %s: %v: %s", CellgwTable, err, strings.TrimSpace(string(out)))
	}
	return true, nil
}

// Remove deletes the cellgw table. Idempotent: the add + delete pair
// succeeds whether or not the table was present, so Stop can call it
// unconditionally.
func (a *NftApplier) Remove() error {
	if err := a.checkEnv(); err != nil {
		return err
	}
	script := fmt.Sprintf("add table inet %s\ndelete table inet %s\n", CellgwTable, CellgwTable)
	if err := a.Runner.RunScript(script); err != nil {
		return fmt.Errorf("cellgw nft: 删除规则表失败: %w", err)
	}
	return nil
}
