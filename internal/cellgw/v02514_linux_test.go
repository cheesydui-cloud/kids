//go:build linux

package cellgw

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestV02514StaleChildHelper is not a test: it is the stale child
// the finder test below spawns. Re-executed as a separate process
// with the gateway child's argv shape (`cellgw --config <path>`),
// it binds the requested address and sleeps, playing a cellgw
// child orphaned by a previous daemon. Without the env marker it
// returns immediately (its normal `go test` run).
func TestV02514StaleChildHelper(t *testing.T) {
	if os.Getenv("CELLGW_V02514_HELPER") != "1" {
		return
	}
	ln, err := net.Listen("tcp", os.Getenv("CELLGW_V02514_ADDR"))
	if err != nil {
		os.Exit(3)
	}
	_ = ln
	time.Sleep(60 * time.Second)
	os.Exit(0)
}

// The finder must recognise a real stale child process (by exe and
// by its cellgw/config argv), must not finger an unrelated
// process, and the real claim must reap the stale child and take
// its port.
func TestV02514FindStaleCellgwChildrenAndClaim(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	addr := freeTCPAddr(t)

	cmd := exec.Command(os.Args[0], "-test.run=^TestV02514StaleChildHelper$", "--", "cellgw", "--config", cfgPath)
	cmd.Env = append(os.Environ(),
		"CELLGW_V02514_HELPER=1",
		"CELLGW_V02514_ADDR="+addr)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()
	stalePid := cmd.Process.Pid

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !found {
		for _, pid := range findStaleCellgwChildren(exe, cfgPath) {
			if pid == stalePid {
				found = true
			}
		}
		if !found {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !found {
		t.Fatalf("stale child pid %d not recognised (exe=%s cfg=%s)", stalePid, exe, cfgPath)
	}

	// An unrelated process is never fingered.
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = sleeper.Process.Kill()
		_, _ = sleeper.Process.Wait()
	}()
	for _, pid := range findStaleCellgwChildren(exe, cfgPath) {
		if pid == sleeper.Process.Pid {
			t.Fatal("an unrelated process must never be identified as a stale child")
		}
	}

	// Wait until the stale child actually holds the port (it may
	// still be starting when the finder first spots it).
	claims := []portClaim{{network: "tcp", addr: addr, label: "DoT"}}
	heldDeadline := time.Now().Add(10 * time.Second)
	for {
		if held, _ := firstHeldClaim(claims); held != nil {
			break
		}
		if time.Now().After(heldDeadline) {
			t.Fatal("stale child never bound the port")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The real claim reaps the stale child and takes the port.
	err = claimPorts(claims, 15*time.Second, func() []int {
		return findStaleCellgwChildren(exe, cfgPath)
	}, terminateProcess)
	if err != nil {
		t.Fatalf("claim against a real stale child failed: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stale child did not exit after the claim terminated it")
	}
}
