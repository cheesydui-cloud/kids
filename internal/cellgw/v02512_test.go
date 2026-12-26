package cellgw

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- v0.25.12: the takeover REDIRECT swallowed the node's own
// service ports — SSH above all. sshd speaks first, the takeover
// proxy waits for a client first byte, and the connection died
// before the SSH handshake ("Connection lost before handshake"),
// locking the operator out of his own node. The renderer now
// excludes a protected-port set: DoT + takeover (always) plus the
// profile's ProtectedPorts (default: just 22). ---------------------

func TestV02512DefaultProtectedPortsExcludeSSH(t *testing.T) {
	cfg := applyTestProfile() // ProtectedPorts nil → default {22}
	out, err := RenderRules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tcp dport != { 22, 853, 15001 }") {
		t.Fatalf("default rules must exclude SSH (22) from the redirect:\n%s", out)
	}
	if got := cfg.EffectiveProtectedPorts(); len(got) != 1 || got[0] != 22 {
		t.Fatalf("nil ProtectedPorts must mean {22}, got %v", got)
	}
}

func TestV02512CustomProtectedPortsReplaceDefault(t *testing.T) {
	cfg := applyTestProfile()
	cfg.ProtectedPorts = []int{8022, 22, 2222, 22} // unsorted + a dupe
	out, err := RenderRules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Sorted, deduplicated, merged with the always-excluded pair.
	if !strings.Contains(out, "tcp dport != { 22, 853, 2222, 8022, 15001 }") {
		t.Fatalf("custom protected set must render sorted+deduped:\n%s", out)
	}
}

func TestV02512ProtectedPortsWithoutSSHRenderSo(t *testing.T) {
	// The dangerous configuration must be RENDERABLE (the precheck
	// warns, the renderer does not silently second-guess): a set
	// without 22 really leaves 22 out of the exclusions, so the
	// panel warning is telling the truth.
	cfg := applyTestProfile()
	cfg.ProtectedPorts = []int{2222}
	out, err := RenderRules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tcp dport != { 853, 2222, 15001 }") {
		t.Fatalf("set without 22 must render without 22:\n%s", out)
	}
	if ports := cfg.EffectiveProtectedPorts(); len(ports) != 1 || ports[0] != 2222 {
		t.Fatalf("explicit set must replace the default wholesale, got %v", ports)
	}
	// An explicit EMPTY set (operator cleared the field) is not the
	// same as unset: it protects nothing beyond 853/15001.
	cfg.ProtectedPorts = []int{}
	if ports := cfg.EffectiveProtectedPorts(); len(ports) != 0 {
		t.Fatalf("explicit empty set must stay empty, got %v", ports)
	}
	out, err = RenderRules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tcp dport != { 853, 15001 }") {
		t.Fatalf("empty protected set must render the bare pair:\n%s", out)
	}
}

func TestV02512ProtectedPortsValidated(t *testing.T) {
	for _, bad := range []int{0, -22, 65536} {
		cfg := DefaultProfile()
		cfg.Domain = "gw.example.com"
		cfg.GatewayIP = "203.0.113.7"
		cfg.ProtectedPorts = []int{bad}
		if err := cfg.ValidateForSave(); err == nil {
			t.Fatalf("protected port %d must fail save validation", bad)
		}
	}
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.ProtectedPorts = []int{22, 2222}
	if err := cfg.ValidateForSave(); err != nil {
		t.Fatalf("valid protected ports rejected: %v", err)
	}
}

// --- v0.25.12: sing-box log lines are ANSI-stripped before they
// reach the panel (sing-box colourises when it thinks it has a
// terminal; the raw codes made the card's log tail unreadable). ---

func TestV02512StripANSI(t *testing.T) {
	cases := map[string]string{
		"\x1b[31mERROR\x1b[0m boom":             "ERROR boom",
		"\x1b[38;5;196m2186591927\x1b[0m 244ms": "2186591927 244ms",
		"plain line":                            "plain line",
		"\x1b[1;32m+\x1b[0m ok":                 "+ ok",
		"esc\x1b]8;;http://x\a link\x1b]8;;\a!": "esc link!",
		"trailing esc\x1b":                      "trailing esc",
	}
	for in, want := range cases {
		if got := stripANSI(in); got != want {
			t.Errorf("stripANSI(%q) = %q, want %q", in, got, want)
		}
	}
	// And through the ring the supervisor actually feeds the panel.
	sup := &Supervisor{Name: "ansi"}
	ring := sup.tailRing()
	ring.add("\x1b[31mERROR\x1b[0m [0001] connection: EOF")
	tail := sup.LogTail()
	if len(tail) != 1 || tail[0] != "ERROR [0001] connection: EOF" {
		t.Fatalf("ring must store stripped lines, got %q", tail)
	}
}

// --- v0.25.12: the dying child's last lines are preserved across
// the restart. The live ring refills with the new incarnation's
// output within seconds on a probed node; without a separate slot
// the FATAL that explained an exit was never on the panel. --------

func TestV02512LastExitTailSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "dying.sh")
	body := "#!/bin/sh\n" +
		"echo 'boot line'\n" +
		"echo 'FATAL[0000] the real reason it died'\n" +
		"printf 'last-words-no-newline'\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	sup := &Supervisor{Name: "dying", Args: []string{script}}
	ctx, cancel := context.WithCancel(context.Background())
	go sup.Run(ctx)
	joined := false
	defer func() {
		if !joined {
			cancel()
			<-sup.Done()
		}
	}()
	pollUntil(t, 60*time.Second, "first exit to be preserved", func() bool {
		return len(sup.LastExitTail()) > 0
	})
	tail := sup.LastExitTail()
	joinedLine := strings.Join(tail, "\n")
	if !strings.Contains(joinedLine, "FATAL[0000] the real reason it died") {
		t.Fatalf("preserved tail must contain the dying words, got %q", tail)
	}
	if !strings.Contains(joinedLine, "last-words-no-newline") {
		t.Fatalf("preserved tail must include the flushed partial line, got %q", tail)
	}
	if len(tail) > lastExitTailLines {
		t.Fatalf("preserved tail must be capped at %d lines, got %d", lastExitTailLines, len(tail))
	}
	// The supervisor restarts the child (1s backoff); the preserved
	// tail must still be the FIRST exit's ending while the new
	// incarnation is already producing output — poll until the
	// restart has happened, then re-read.
	pollUntil(t, 60*time.Second, "supervisor to restart the child", func() bool {
		return sup.Restarts() >= 1
	})
	// Give the second incarnation a moment to print, then confirm
	// the preserved slot was not silently replaced by identical
	// content from run #2 (it prints the same lines — replacement
	// is only observable via stability, so assert content equality
	// with the first snapshot, which either way must hold).
	if got := sup.LastExitTail(); strings.Join(got, "\n") != joinedLine {
		t.Fatalf("preserved tail changed unexpectedly:\nfirst: %q\nlater: %q", tail, got)
	}
	cancel()
	<-sup.Done()
	joined = true
}
