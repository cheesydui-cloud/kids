package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The matcher is the safety boundary of the legacy cleanup: it must
// recognise our own retired gateway processes and NOTHING else.
func TestLegacyProcKind(t *testing.T) {
	dir := "/var/lib/nft/cellgw"
	cases := []struct {
		name string
		argv []string
		exe  string
		want string
	}{
		{"child by mode", []string{"/usr/local/bin/nft-agent", "cellgw", "--config", dir + "/config.json"}, "/usr/local/bin/nft-agent", "child"},
		{"child deleted binary", []string{"nft-agent", "cellgw", "--config", dir + "/config.json"}, "/usr/local/bin/nft-agent", "child"},
		{"child by config path", []string{"/usr/local/bin/nft-agent", "run", "--config", dir + "/config.json"}, "/usr/local/bin/nft-agent", "child"},
		{"singbox payload binary", []string{dir + "/singbox/sing-box", "run", "-c", dir + "/singbox/config.json"}, dir + "/singbox/sing-box", "singbox"},
		{"singbox system binary our config", []string{"/usr/bin/sing-box", "run", "-c", dir + "/singbox/config.json"}, "/usr/bin/sing-box", "singbox"},
		// Strangers that must never match:
		{"child of another instance", []string{"/usr/local/bin/nft-agent", "cellgw", "--config", "/var/lib/other/cellgw/config.json"}, "/usr/local/bin/nft-agent", ""},
		{"child mode without our dir", []string{"/usr/local/bin/nft-agent", "cellgw"}, "/usr/local/bin/nft-agent", ""},
		{"singbox adjacent prefix dir", []string{"/usr/bin/sing-box", "run", "-c", "/var/lib/nft/cellgw2/config.json"}, "/usr/bin/sing-box", ""},
		{"the daemon itself", []string{"/usr/local/bin/nft-agent", "daemon", "--state", "/var/lib/nft/state.json"}, "/usr/local/bin/nft-agent", ""},
		{"someone elses sing-box", []string{"/usr/bin/sing-box", "run", "-c", "/etc/sing-box/config.json"}, "/usr/bin/sing-box", ""},
		{"unrelated sleeper", []string{"sleep", "30"}, "/usr/bin/sleep", ""},
		{"empty argv", nil, "", ""},
		{"tui mode", []string{"/usr/local/bin/nft-agent"}, "/usr/local/bin/nft-agent", ""},
	}
	for _, c := range cases {
		if got := legacyProcKind(c.argv, c.exe, dir); got != c.want {
			t.Errorf("%s: legacyProcKind(%v, %q) = %q, want %q", c.name, c.argv, c.exe, got, c.want)
		}
	}
}

// TestSignalLegacyProcessesRechecksIdentity (audit R3): signalling
// must re-read each pid's identity at signal time. A pid whose current
// identity does not match (the scan-time process exited and the pid was
// reused, simulated here by a plain unrelated sleeper) must NOT be
// signalled, while a process that still matches must be.
func TestSignalLegacyProcessesRechecksIdentity(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "cellgw")
	singDir := filepath.Join(dir, "singbox")
	if err := os.MkdirAll(singDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	fakeSB := filepath.Join(singDir, "sing-box")
	if err := os.WriteFile(fakeSB, data, 0o755); err != nil {
		t.Fatal(err)
	}
	ours := exec.Command(fakeSB, "30")
	if err := ours.Start(); err != nil {
		t.Fatal(err)
	}
	oursDone := make(chan error, 1)
	go func() { oursDone <- ours.Wait() }()

	stranger := exec.Command(sleep, "30")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	defer stranger.Process.Kill() //nolint:errcheck

	sent := signalLegacyProcesses(dir, []int{stranger.Process.Pid, ours.Process.Pid}, syscall.SIGTERM)
	if sent != 1 {
		t.Fatalf("signalled %d processes, want exactly 1 (only the still-matching one)", sent)
	}
	select {
	case <-oursDone:
	case <-time.After(3 * time.Second):
		t.Fatal("matching process was not signalled")
	}
	if err := stranger.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("non-matching (reused) pid was signalled: %v", err)
	}
}

// TestRunCleanupCommandTimeout (audit R3): a hung cleanup helper must
// be cut off by its timeout instead of blocking startup forever.
func TestRunCleanupCommandTimeout(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	start := time.Now()
	if err := runCleanupCommand(sleep, 100*time.Millisecond, "30"); err == nil {
		t.Fatal("expected a timeout error from the hung command")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("command ran %s despite a 100ms timeout", elapsed)
	}
}

// Live drill: a process shaped like the gateway's sing-box (binary
// copied into the gateway dir, config path inside it) is reaped; an
// unrelated process is left alone; the daemon state file is not
// touched; the gateway dir is removed.
func TestCleanupLegacyCellgwLive(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	root := t.TempDir()
	statePath := filepath.Join(root, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"rules":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "cellgw")
	singDir := filepath.Join(dir, "singbox")
	if err := os.MkdirAll(singDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Fake sing-box: a sleeper whose executable lives in the gateway dir.
	fakeSB := filepath.Join(singDir, "sing-box")
	data, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeSB, data, 0o755); err != nil {
		t.Fatal(err)
	}
	// A plain sleeper whose executable lives in the gateway dir: the
	// exe-under-dir rule alone must catch it.
	sb := exec.Command(fakeSB, "30")
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	sbDone := make(chan error, 1)
	go func() { sbDone <- sb.Wait() }()

	stranger := exec.Command(sleep, "30")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	defer stranger.Process.Kill() //nolint:errcheck

	CleanupLegacyCellgw(statePath)

	// sing-box-shaped process must be gone (Wait returning is the
	// proof — signal 0 would still succeed on an unreaped zombie).
	select {
	case <-sbDone:
	case <-time.After(3 * time.Second):
		t.Fatal("gateway-shaped process survived cleanup")
	}
	// Stranger must still be alive.
	if err := stranger.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unrelated process was killed: %v", err)
	}
	// Gateway dir removed, daemon state untouched.
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("cellgw dir still present: %v", err)
	}
	got, err := os.ReadFile(statePath)
	if err != nil || string(got) != `{"rules":[]}` {
		t.Fatalf("daemon state file changed: %q, %v", got, err)
	}
	// Idempotent: a second run is a no-op and must not error or kill
	// the stranger.
	CleanupLegacyCellgw(statePath)
	if err := stranger.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unrelated process killed by second cleanup: %v", err)
	}
}
