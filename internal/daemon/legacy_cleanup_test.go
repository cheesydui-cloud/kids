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
