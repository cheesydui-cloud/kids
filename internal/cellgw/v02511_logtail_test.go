package cellgw

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- v0.25.11: the sing-box child's own log tail rides in the
// status report. Until this existed, a failing vless exit showed
// the panel only the SOCKS layer's "general SOCKS server failure";
// the real reason (landing unreachable, REALITY rejected, timeout)
// sat in sing-box's stderr on the node, invisible from the panel.

func TestV02511SupervisorLogTailRing(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "chatty.sh")
	longLine := strings.Repeat("x", logTailLineMax+100)
	body := "#!/bin/sh\n" +
		"i=1; while [ $i -le 40 ]; do echo \"line-$i\"; i=$((i+1)); done\n" +
		"echo '" + longLine + "'\n" +
		"echo 'err-marker' >&2\n" +
		"printf 'partial-tail-no-newline'\n" +
		// exec, so the supervisor's kill lands on the sleeper
		// itself: a forked sleep would inherit the pipes and
		// cmd.Wait (hence Done) would block until it exits alone.
		"exec sleep 20\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	sup := &Supervisor{Name: "chatty", Args: []string{script}}
	ctx, cancel := context.WithCancel(context.Background())
	go sup.Run(ctx)
	joined := false
	defer func() {
		if !joined {
			cancel()
			<-sup.Done()
		}
	}()

	contains := func(tail []string, want string) bool {
		for _, l := range tail {
			if l == want {
				return true
			}
		}
		return false
	}
	// The budget is a LOAD budget, not a logic one: the burst lands
	// in well under a second unloaded, but `go test ./...` runs all
	// package binaries in parallel and on a throttled box the
	// child's first output can be starved far beyond that.
	pollUntil(t, 60*time.Second, "log tail to fill with the burst", func() bool {
		tail := sup.LogTail()
		return len(tail) == logTailLines && contains(tail, "line-40") && contains(tail, "err-marker")
	})
	tail := sup.LogTail()
	if contains(tail, "line-1") {
		t.Fatalf("oldest lines must be evicted past %d, tail starts at %q", logTailLines, tail[0])
	}
	truncated := ""
	for _, l := range tail {
		if strings.HasPrefix(l, "xxxx") {
			truncated = l
		}
	}
	if truncated == "" {
		t.Fatal("the over-long line is missing from the tail")
	}
	if n := len([]rune(truncated)); n != logTailLineMax+1 || !strings.HasSuffix(truncated, "…") {
		t.Fatalf("long line truncated to %d runes, want %d + ellipsis: %.20q…", n, logTailLineMax, truncated)
	}
	// The partial line has produced no newline and the child is
	// still alive: it must NOT be in the tail yet (it only lands
	// when completed or flushed at exit).
	if contains(tail, "partial-tail-no-newline") {
		t.Fatal("partial line surfaced before the child exited")
	}

	cancel()
	<-sup.Done()
	joined = true
	tail = sup.LogTail()
	if len(tail) == 0 || tail[len(tail)-1] != "partial-tail-no-newline" {
		t.Fatalf("trailing partial line must be flushed at exit, tail ends with %q", tail)
	}
}

func TestV02511SingBoxLogTailSurfacesInStatus(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sing-box")
	// check passes, version fine, run stays alive (like the real
	// sick case: process up, dials failing) and explains itself on
	// stderr the way a REALITY rejection would.
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"version\" ]; then echo \"sing-box version 1.12.0\"; exit 0; fi\n" +
		"if [ \"$1\" = \"check\" ]; then exit 0; fi\n" +
		"echo 'ERROR outbound/vless: dial tcp 203.0.113.42:44103: connect: connection refused' >&2\n" +
		"echo 'ERROR connection: open connection to example.com:443 using outbound/vless: connection refused' >&2\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := linkService(t, "trojan://pw@203.0.113.42:443?sni=t.example.com#x", bin)
	ctx, cancel := context.WithCancel(context.Background())
	if _, _, err := svc.buildExit(ctx); err != nil {
		cancel()
		t.Fatalf("buildExit: %v", err)
	}
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		svc.statusLoop(ctx)
	}()
	// Same join discipline as the v0.25.11 flake fix: signal, then
	// wait for BOTH background loops to really finish before the
	// TempDir cleanup runs.
	defer func() {
		cancel()
		<-statusDone
		if svc.singbox != nil && svc.singbox.sup != nil {
			<-svc.singbox.sup.Done()
		}
	}()
	statusPath := filepath.Join(svc.cfg.WorkDir, "status.json")
	pollUntil(t, 15*time.Second, "sing-box log tail to surface in status.json", func() bool {
		b, err := os.ReadFile(statusPath)
		if err != nil {
			return false
		}
		return strings.Contains(string(b), `"singbox_log_tail"`) &&
			strings.Contains(string(b), "connection refused")
	})
	b, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	var st Status
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.SingBoxLogTail) == 0 {
		t.Fatal("status carries no singbox_log_tail")
	}
	joined := strings.Join(st.SingBoxLogTail, "\n")
	if !strings.Contains(joined, "outbound/vless") || !strings.Contains(joined, "connection refused") {
		t.Fatalf("tail must carry sing-box's own words, got: %q", joined)
	}
	if len(st.SingBoxLogTail) > logTailLines {
		t.Fatalf("tail exceeds its bound: %d lines", len(st.SingBoxLogTail))
	}
}
