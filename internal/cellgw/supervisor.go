package cellgw

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Supervisor runs one child process and keeps it alive: restart with
// backoff on exit, and kill it if its RSS exceeds the memory cap. It is
// how nft-agent runs the cellgw child, and how cellgw runs sing-box —
// one supervision model for both hops (design §1/§4: a crashed gateway
// must never take the forwarding data plane with it, and a runaway one
// must not eat the node).
type Supervisor struct {
	Name       string
	Args       []string // argv (Args[0] = binary)
	Env        []string // extra environment
	Dir        string   // working directory
	MemLimitMB int      // 0 = no RSS watchdog
	Logger     *log.Logger

	mu       sync.Mutex
	restarts int
	lastExit string
	running  bool
}

func (s *Supervisor) logf(format string, args ...any) {
	l := s.Logger
	if l == nil {
		l = log.Default()
	}
	l.Printf("cellgw-supervisor[%s]: %s", s.Name, fmt.Sprintf(format, args...))
}

// Restarts reports how many times the child has been restarted.
func (s *Supervisor) Restarts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restarts
}

// Running reports whether the child is currently up (best effort).
func (s *Supervisor) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// LastExit describes the most recent child exit.
func (s *Supervisor) LastExit() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastExit
}

// Run blocks until ctx is cancelled, supervising the child.
func (s *Supervisor) Run(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := s.runOnce(ctx)
		s.mu.Lock()
		s.running = false
		if err != nil {
			s.lastExit = err.Error()
		} else {
			s.lastExit = "exit 0"
		}
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		s.restarts++
		s.mu.Unlock()
		s.logf("child exited (%v), restarting in %v", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second // healthy run resets backoff
		} else if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (s *Supervisor) runOnce(ctx context.Context) error {
	if len(s.Args) == 0 {
		return fmt.Errorf("no command configured")
	}
	cmd := exec.CommandContext(ctx, s.Args[0], s.Args[1:]...)
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Dir = s.Dir
	cmd.Stdout = &logWriter{logf: s.logf, tag: "stdout"}
	cmd.Stderr = &logWriter{logf: s.logf, tag: "stderr"}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	s.mu.Lock()
	s.running = true
	s.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var watchdog <-chan time.Time
	var ticker *time.Ticker
	if s.MemLimitMB > 0 {
		ticker = time.NewTicker(5 * time.Second)
		watchdog = ticker.C
		defer ticker.Stop()
	}
	for {
		select {
		case err := <-done:
			return err
		case <-watchdog:
			rss := processRSSMB(cmd.Process.Pid)
			if rss > s.MemLimitMB {
				s.logf("child pid %d RSS %dMB exceeds cap %dMB, killing", cmd.Process.Pid, rss, s.MemLimitMB)
				_ = cmd.Process.Kill()
			}
		}
	}
}

// processRSSMB reads VmRSS from /proc (Linux). Returns 0 when unknown.
func processRSSMB(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			f := strings.Fields(line)
			if len(f) == 2 {
				kb, _ := strconv.Atoi(f[1])
				return kb / 1024
			}
		}
	}
	return 0
}

type logWriter struct {
	logf func(string, ...any)
	tag  string
	buf  strings.Builder
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	for {
		s := w.buf.String()
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			break
		}
		w.logf("%s: %s", w.tag, s[:i])
		w.buf.Reset()
		w.buf.WriteString(s[i+1:])
	}
	return len(p), nil
}
