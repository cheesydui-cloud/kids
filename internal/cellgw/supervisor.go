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

	mu           sync.Mutex
	restarts     int
	lastExit     string
	running      bool
	tail         *lineRing
	lastExitTail []string
	// failWindow/latched implement the restart circuit breaker
	// (audit D5): a child that keeps failing fast (config error,
	// bad certificate) must stop and say so, not crash-loop forever
	// at the backoff cap.
	failWindow []time.Time
	latched    string

	doneOnce sync.Once
	doneCh   chan struct{}
}

// logTailLines bounds the child-output tail a Supervisor keeps
// (v0.25.11): enough lines to contain a sing-box dial failure and
// the warnings around it, small enough to ride in every status
// report. logTailLineMax truncates a single line so one pathological
// line cannot crowd the rest out.
const (
	logTailLines   = 30
	logTailLineMax = 400
)

// lineRing is a bounded FIFO of child output lines, newest last.
type lineRing struct {
	mu    sync.Mutex
	lines []string
}

// stripANSI removes terminal escape sequences (SGR colours above
// all) from a child output line. sing-box colourises its log when it
// thinks it has a terminal, and the raw codes ([31mERROR[0m …) made
// the panel's log tail unreadable (v0.25.12). CSI sequences
// (ESC [ params final) and OSC sequences (ESC ] … BEL / ESC \) are
// stripped; a lone ESC is dropped.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c != '\x1b' {
			b.WriteByte(c)
			i++
			continue
		}
		if i+1 >= len(s) {
			break // trailing lone ESC
		}
		switch s[i+1] {
		case '[': // CSI: params/intermediates then a final byte @–~
			j := i + 2
			for j < len(s) && !(s[j] >= 0x40 && s[j] <= 0x7e) {
				j++
			}
			if j < len(s) {
				j++
			}
			i = j
		case ']': // OSC: until BEL or ESC \
			j := i + 2
			for j < len(s) && s[j] != '\a' && !(s[j] == '\x1b' && j+1 < len(s) && s[j+1] == '\\') {
				j++
			}
			if j < len(s) && s[j] == '\a' {
				j++
			} else if j+1 < len(s) {
				j += 2
			} else {
				j = len(s)
			}
			i = j
		default: // two-byte escape
			i += 2
		}
	}
	return b.String()
}

func (r *lineRing) add(line string) {
	line = stripANSI(line)
	line = strings.TrimSuffix(line, "\r")
	if rs := []rune(line); len(rs) > logTailLineMax {
		line = string(rs[:logTailLineMax]) + "…"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	if len(r.lines) > logTailLines {
		r.lines = append([]string(nil), r.lines[len(r.lines)-logTailLines:]...)
	}
}

func (r *lineRing) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lines) == 0 {
		return nil
	}
	return append([]string(nil), r.lines...)
}

func (s *Supervisor) tailRing() *lineRing {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tail == nil {
		s.tail = &lineRing{}
	}
	return s.tail
}

// LogTail returns the child's most recent stdout/stderr lines
// (oldest first, at most logTailLines). It exists because the
// child's own diagnostics — e.g. WHY sing-box refused a vless dial —
// otherwise live only in the agent's log file, which the panel (and
// therefore the operator) can never see: the SOCKS layer reports a
// bare "general SOCKS server failure" and the real reason dies with
// the log. Only output LINES are kept, never the child's argv or
// generated config contents.
func (s *Supervisor) LogTail() []string {
	s.mu.Lock()
	tail := s.tail
	s.mu.Unlock()
	if tail == nil {
		return nil
	}
	return tail.snapshot()
}

// lastExitTailLines is how many of the dying child's final output
// lines are preserved across the restart (v0.25.12). The live ring
// alone cannot testify about an exit: after the supervisor restarts
// the child, fresh output pushes the dead incarnation's last words
// out of the 30-line ring within seconds on a busy node, so the one
// FATAL that explained the exit was never on the panel when the
// operator looked.
const lastExitTailLines = 5

// LastExitTail returns the preserved final output lines of the most
// recent child exit (oldest first), or nil when the child has never
// exited. Unlike LogTail it is NOT overwritten by the restarted
// child's output; it is replaced only by the NEXT exit.
func (s *Supervisor) LastExitTail() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lastExitTail) == 0 {
		return nil
	}
	return append([]string(nil), s.lastExitTail...)
}

// Done returns a channel closed when Run returns. It changes no
// supervision behaviour; it exists so a caller that must join the
// supervisor (a shutdown path, or a test about to remove the child's
// working directory) can wait for the real exit instead of assuming
// cancel() was enough. Run must be called at most once per
// Supervisor, as before.
func (s *Supervisor) Done() <-chan struct{} {
	return s.doneChan()
}

func (s *Supervisor) doneChan() chan struct{} {
	s.doneOnce.Do(func() { s.doneCh = make(chan struct{}) })
	return s.doneCh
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

// Latched returns the circuit-breaker message once the supervisor has
// given up restarting (audit D5), or "" while it is still trying.
func (s *Supervisor) Latched() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latched
}

// Breaker limits: this many failed starts inside the window stop the
// supervisor. A run that survives a minute counts as healthy and is
// not a failure (the existing backoff reset already treats it so).
// Vars, not consts, so tests can shrink the budget (the backoff
// ladder makes a full-budget latch take ~90s of wall time).
var (
	breakerMaxFailures = 8
	breakerWindow      = 10 * time.Minute
)

// Run blocks until ctx is cancelled, supervising the child.
func (s *Supervisor) Run(ctx context.Context) {
	defer close(s.doneChan())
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
		// Preserve the dying child's last lines BEFORE the restart
		// refills the ring (v0.25.12): runOnce has flushed the final
		// partial line by now, so the ring holds the complete ending.
		if tail := s.tail; tail != nil {
			lines := tail.snapshot()
			if len(lines) > lastExitTailLines {
				lines = lines[len(lines)-lastExitTailLines:]
			}
			s.lastExitTail = lines
		}
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		// Circuit breaker (audit D5): count fast failures in a
		// sliding window; at the limit, latch the reason into the
		// status surface and stop instead of crash-looping forever.
		if err != nil && time.Since(started) <= time.Minute {
			now := time.Now()
			s.mu.Lock()
			cutoff := now.Add(-breakerWindow)
			kept := s.failWindow[:0]
			for _, t := range s.failWindow {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			s.failWindow = append(kept, now)
			count := len(s.failWindow)
			if count >= breakerMaxFailures {
				s.latched = fmt.Sprintf("supervisor stopped: %d failed starts in %v (last: %v)", count, breakerWindow, err)
				s.lastExit = s.latched
				s.mu.Unlock()
				s.logf("circuit breaker open: %s", s.latched)
				return
			}
			s.mu.Unlock()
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
	ring := s.tailRing()
	sink := func(line string) { ring.add(line) }
	stdoutW := &logWriter{logf: s.logf, tag: "stdout", sink: sink}
	stderrW := &logWriter{logf: s.logf, tag: "stderr", sink: sink}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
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
			// cmd.Wait has drained both pipes by now; emit any
			// trailing partial line (a crash message with no final
			// newline is exactly the line the tail exists for).
			stdoutW.flush()
			stderrW.flush()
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
	sink func(string) // optional: receives each completed line (raw)
	buf  strings.Builder
}

func (w *logWriter) emit(line string) {
	w.logf("%s: %s", w.tag, line)
	if w.sink != nil {
		w.sink(line)
	}
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	for {
		s := w.buf.String()
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			break
		}
		w.emit(s[:i])
		w.buf.Reset()
		w.buf.WriteString(s[i+1:])
	}
	return len(p), nil
}

// flush emits a trailing partial line (no newline yet). Called once
// the child has exited and its pipes are drained.
func (w *logWriter) flush() {
	if w.buf.Len() == 0 {
		return
	}
	w.emit(w.buf.String())
	w.buf.Reset()
}
