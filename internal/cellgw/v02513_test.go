package cellgw

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// v0.25.13 regression suite: the sing-box SOCKS-port takeover.
//
// On the pilot node, switching the distributed sing-box version
// orphaned the old sing-box (its parent cellgw child died by
// SIGKILL, nobody killed the grandchild), the orphan kept holding
// 127.0.0.1:16080, and every new sing-box FATALed on the bind and
// crash-looped. These tests pin the three takeover guarantees:
// our own stale sing-box is reaped, a stranger's process is never
// killed, and a port that frees on its own is simply waited out.
//
// The suite re-executes the test binary in two helper roles,
// dispatched from TestMain by environment:
//   - CELLGW_PORT_HOLDER=1: hold a TCP port for a bounded lifetime.
//   - CELLGW_FAKE_SINGBOX=1: behave like a sing-box binary
//     (version / check / run -c <cfg> that really listens).

func TestMain(m *testing.M) {
	if os.Getenv("CELLGW_PORT_HOLDER") == "1" {
		os.Exit(portHolderMain())
	}
	if os.Getenv("CELLGW_FAKE_SINGBOX") == "1" {
		os.Exit(fakeSingBoxMain(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// portHolderMain listens on CELLGW_HOLDER_ADDR and exits 0 after
// CELLGW_HOLDER_LIFETIME_MS. Exiting 0 (vs dying by signal) is how
// tests tell "released on its own" apart from "was killed".
func portHolderMain() int {
	addr := os.Getenv("CELLGW_HOLDER_ADDR")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return 3
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	ms, _ := strconv.Atoi(os.Getenv("CELLGW_HOLDER_LIFETIME_MS"))
	if ms <= 0 {
		ms = 30000
	}
	time.Sleep(time.Duration(ms) * time.Millisecond)
	return 0
}

// fakeSingBoxMain is the test binary masquerading as a sing-box
// executable: `version` prints a version, `check` succeeds, and
// `run -c <cfg>` listens on the config's SOCKS port until killed —
// the behaviour the takeover has to reckon with.
func fakeSingBoxMain(args []string) int {
	if len(args) == 0 {
		return 2
	}
	switch args[0] {
	case "version":
		_, _ = os.Stdout.WriteString("sing-box version 1.14.11\n")
		return 0
	case "check":
		return 0
	case "run":
		cfgPath := ""
		for i, a := range args {
			if a == "-c" && i+1 < len(args) {
				cfgPath = args[i+1]
			}
		}
		b, err := os.ReadFile(cfgPath)
		if err != nil {
			return 1
		}
		var doc struct {
			Inbounds []struct {
				ListenPort int `json:"listen_port"`
			} `json:"inbounds"`
		}
		if err := json.Unmarshal(b, &doc); err != nil || len(doc.Inbounds) == 0 {
			return 1
		}
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(doc.Inbounds[0].ListenPort))
		if err != nil {
			// The real binary's FATAL bind failure, in exit code.
			return 1
		}
		for {
			c, err := ln.Accept()
			if err != nil {
				return 1
			}
			_ = c.Close()
		}
	}
	return 2
}

// spawnPortHolder starts a helper process holding addr. When
// cfgArg is non-empty it rides on the helper's command line — the
// "this is our sing-box" witness the finder keys on.
func spawnPortHolder(t *testing.T, addr, cfgArg string, lifetime time.Duration) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var argv []string
	if cfgArg != "" {
		argv = append(argv, cfgArg)
	}
	cmd := exec.Command(exe, argv...)
	cmd.Env = append(os.Environ(),
		"CELLGW_PORT_HOLDER=1",
		"CELLGW_HOLDER_ADDR="+addr,
		"CELLGW_HOLDER_LIFETIME_MS="+strconv.Itoa(int(lifetime/time.Millisecond)),
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitListening(t, addr)
	return cmd
}

func waitListening(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("nothing listening on %s after 5s", addr)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func TestV02513ClaimFreePort(t *testing.T) {
	addr := freeAddr(t)
	start := time.Now()
	if err := claimSocksPort(addr, 3*time.Second, nil); err != nil {
		t.Fatalf("claim on a free port: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("claim on a free port must be immediate")
	}
}

func TestV02513ClaimNeverKillsStranger(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()
	// The real finder, pointed at identifiers that match nothing:
	// a holder it cannot recognise as ours must survive untouched.
	err = claimSocksPort(addr, 600*time.Millisecond, func() []int {
		return findOurSingBoxProcesses(filepath.Join(t.TempDir(), "sing-box"), filepath.Join(t.TempDir(), "singbox.json"))
	})
	if err == nil {
		t.Fatal("claim must fail when a stranger holds the port past the deadline")
	}
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("stranger listener was harmed by the claim: %v", err)
	}
	_ = c.Close()
}

func TestV02513ClaimReapsOurStaleSingBox(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process identification is /proc-based")
	}
	addr := freeAddr(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "singbox.json")
	binPath := filepath.Join(dir, "sing-box")
	holder := spawnPortHolder(t, addr, cfgPath, 30*time.Second)
	if err := claimSingBoxSocks(binPath, cfgPath, addr, 5*time.Second); err != nil {
		t.Fatalf("claim against our own stale sing-box: %v", err)
	}
	if err := holder.Wait(); err == nil {
		t.Fatal("stale sing-box exited 0 — it was not terminated by the claim")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port not bindable after the reap: %v", err)
	}
	_ = ln.Close()
}

func TestV02513ClaimWaitsForNaturalRelease(t *testing.T) {
	addr := freeAddr(t)
	// No cfgArg on the command line: the finder must NOT claim this
	// holder as ours, so the claim can only succeed by waiting for
	// the holder's own exit.
	holder := spawnPortHolder(t, addr, "", 700*time.Millisecond)
	dir := t.TempDir()
	err := claimSocksPort(addr, 5*time.Second, func() []int {
		return findOurSingBoxProcesses(filepath.Join(dir, "sing-box"), filepath.Join(dir, "singbox.json"))
	})
	if err != nil {
		t.Fatalf("claim should have waited out the holder: %v", err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatalf("holder should have exited on its own (exit 0), got: %v", err)
	}
}

func TestV02513FinderRecognisesReplacedBinary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process identification is /proc-based")
	}
	dir := t.TempDir()
	binPath := filepath.Join(dir, "sing-box")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	// Run the holder FROM the copied binary: its /proc exe is
	// binPath itself.
	cmd := exec.Command(binPath)
	cmd.Env = append(os.Environ(),
		"CELLGW_PORT_HOLDER=1",
		"CELLGW_HOLDER_ADDR="+addr,
		"CELLGW_HOLDER_LIFETIME_MS=30000",
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitListening(t, addr)
	// The distributor's move: replace the binary under the running
	// process. /proc/<pid>/exe now reads "<binPath> (deleted)".
	repl := filepath.Join(dir, ".sing-box.new")
	if err := os.WriteFile(repl, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repl, binPath); err != nil {
		t.Fatal(err)
	}
	found := findOurSingBoxProcesses(binPath, filepath.Join(dir, "singbox.json"))
	pid := cmd.Process.Pid
	ok := false
	for _, p := range found {
		if p == pid {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("finder missed the orphan whose binary was replaced under it (pids=%v, want %d)", found, pid)
	}
	// And an unrelated process (this test binary, no cfg witness,
	// different exe) must never be identified as ours.
	if isOurSingBoxProcess(os.Getpid(), binPath, filepath.Join(dir, "singbox.json")) {
		t.Fatal("the test process itself was misidentified as our sing-box")
	}
}

// linkServiceAt is linkService with an explicit WorkDir, so two
// "generations" can share one node directory like production.
func linkServiceAt(t *testing.T, workDir, link, singBoxPath string) *Service {
	t.Helper()
	prof := linkExitProfile(link)
	prof.CertFile = filepath.Join(workDir, "cert.pem")
	prof.KeyFile = filepath.Join(workDir, "key.pem")
	cfg := NodeConfig{
		WorkDir:     workDir,
		SingBoxPath: singBoxPath,
		Profiles:    []ProfileConfig{prof},
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func TestV02513BuildExitReapsOrphanAcrossGenerations(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process identification is /proc-based")
	}
	workDir := t.TempDir()
	bin := filepath.Join(workDir, "sing-box")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	// Children spawned from here on must behave as sing-box.
	os.Setenv("CELLGW_FAKE_SINGBOX", "1")
	defer os.Unsetenv("CELLGW_FAKE_SINGBOX")

	cfgPath := filepath.Join(workDir, "singbox.json")
	link := "ss://YWVzLTI1Ni1nY206cHc@203.0.113.40:8388#x"

	spawnOrphan := func() *exec.Cmd {
		// A previous generation's sing-box, parent dead, still
		// holding the SOCKS port on the same generated config path.
		doc := `{"inbounds":[{"type":"socks","listen":"127.0.0.1","listen_port":16080}],"outbounds":[]}`
		if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "run", "-c", cfgPath)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		waitListening(t, "127.0.0.1:16080")
		return cmd
	}
	countOurs := func() int {
		return len(findOurSingBoxProcesses(bin, cfgPath))
	}
	waitOurs := func(want int) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if countOurs() == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("our sing-box processes = %d, want %d", countOurs(), want)
	}

	// Generation 1: an orphan from a dead generation holds the
	// port; buildExit must reap it and start its own sing-box.
	orphan1 := spawnOrphan()
	svc1 := linkServiceAt(t, workDir, link, bin)
	ctx1, cancel1 := context.WithCancel(context.Background())
	d, rt, err := svc1.buildExit(ctx1)
	if err != nil {
		t.Fatalf("gen1 buildExit: %v", err)
	}
	if d == nil || rt.Mode != "singbox" {
		t.Fatalf("gen1 runtime = %+v", rt)
	}
	if err := orphan1.Wait(); err == nil {
		t.Fatal("gen1: orphan was not terminated by the takeover")
	}
	waitListening(t, "127.0.0.1:16080")
	waitOurs(1) // exactly the new generation's sing-box

	// Clean shutdown of generation 1, then generation 2 faces a
	// fresh orphan the same way.
	cancel1()
	waitOurs(0)
	orphan2 := spawnOrphan()
	svc2 := linkServiceAt(t, workDir, link, bin)
	ctx2, cancel2 := context.WithCancel(context.Background())
	if _, _, err := svc2.buildExit(ctx2); err != nil {
		t.Fatalf("gen2 buildExit: %v", err)
	}
	if err := orphan2.Wait(); err == nil {
		t.Fatal("gen2: orphan was not terminated by the takeover")
	}
	waitOurs(1)
	cancel2()
	waitOurs(0) // nothing left behind after both generations
}
