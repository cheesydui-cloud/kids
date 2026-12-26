package cellgw

import (
	"context"
	"errors"
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// Regression tests for the v0.25.0 adversarial audit, fixed in v0.25.1.
// Each test names the audit item it pins.

// --- S1: the answer cache must never leak the real foreign IP to the
// phone. The DECISION is cached, the answer is regenerated. ----------

func TestS1RepeatedForeignQueryStaysGateway(t *testing.T) {
	e, _, foreign := testEngine()
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		resp := e.Decide(ctx, queryA("example.com"), clientIP)
		ip := firstA(resp)
		if ip == nil || ip.String() != "203.0.113.7" {
			t.Fatalf("query %d: answer = %v, want gateway IP 203.0.113.7 (S1 regression: real IP 93.184.216.34 leaked)", i+1, ip)
		}
		if resp.Answer[0].Header().Ttl != 60 {
			t.Fatalf("query %d: TTL = %d, want 60", i+1, resp.Answer[0].Header().Ttl)
		}
	}
	// The decision came from the verdict cache after the first lookup:
	// the foreign upstream must have been asked exactly once.
	if foreign.calls != 1 {
		t.Fatalf("foreign upstream calls = %d, want 1 (verdict cached)", foreign.calls)
	}
	// And the real answer is still available to the takeover proxy.
	ips, err := e.ResolveReal(ctx, "example.com")
	if err != nil || len(ips) != 1 || ips[0].String() != "93.184.216.34" {
		t.Fatalf("ResolveReal = %v, %v; want [93.184.216.34]", ips, err)
	}
}

func TestS1RepeatedCNVerdictStaysDirect(t *testing.T) {
	e, _, foreign := testEngine()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		resp := e.Decide(ctx, queryA("unlisted.cn"), clientIP)
		if ip := firstA(resp); ip == nil || ip.String() != "101.226.4.6" {
			t.Fatalf("query %d: answer = %v, want direct CN answer 101.226.4.6", i+1, ip)
		}
	}
	if foreign.calls != 1 {
		t.Fatalf("foreign upstream calls = %d, want 1 (CN verdict cached)", foreign.calls)
	}
}

// --- M3: validation and dialing consume ONE resolution; a rebound
// second answer can never steer the dial. -----------------------------

type flipResolver struct {
	calls int
	first []net.IP
	later []net.IP
}

func (f *flipResolver) Exchange(ctx context.Context, q *dns.Msg, clientSubnet net.IP) (*dns.Msg, error) {
	f.calls++
	ips := f.later
	if f.calls == 1 {
		ips = f.first
	}
	m := new(dns.Msg)
	m.SetReply(q)
	for _, ip := range ips {
		m.Answer = append(m.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30},
			A:   ip,
		})
	}
	return m, nil
}

func TestM3RebindingCannotSteerDial(t *testing.T) {
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.ClientCIDRs = []string{"100.64.0.0/10"}
	cfg.CertFile, cfg.KeyFile = "x", "y"
	// First resolution: public. Every later resolution: the node's own
	// LAN (classic short-TTL rebinding).
	flip := &flipResolver{
		first: []net.IP{net.ParseIP("93.184.216.34")},
		later: []net.IP{net.ParseIP("192.168.99.1")},
	}
	e := NewEngine(cfg, RuleSets{}, &fakeResolver{answers: map[string][]net.IP{}}, flip)
	ctx := context.Background()

	ips, err := ResolveDialTarget(ctx, e, "rebind.example")
	if err != nil {
		t.Fatalf("ResolveDialTarget: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "93.184.216.34" {
		t.Fatalf("dial target = %v, want the validated public IP only", ips)
	}
	// The dial side of the flow asks again (via ResolveReal's cache):
	// it must get the SAME validated set, with no fresh resolution —
	// the rebound private answer can never enter the flow.
	ips2, err := ResolveDialTarget(ctx, e, "rebind.example")
	if err != nil || len(ips2) != 1 || ips2[0].String() != "93.184.216.34" {
		t.Fatalf("second ResolveDialTarget = %v, %v; want cached validated public IP", ips2, err)
	}
	if flip.calls != 1 {
		t.Fatalf("upstream resolutions = %d, want exactly 1 (no re-resolution at dial time)", flip.calls)
	}
}

func TestM3MixedAnswersDialPublicOnly(t *testing.T) {
	// Mixed public+private answers must filter to public only.
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.ClientCIDRs = []string{"100.64.0.0/10"}
	cfg.CertFile, cfg.KeyFile = "x", "y"
	mixed := &fakeResolver{answers: map[string][]net.IP{
		"mixed.example": {net.ParseIP("10.0.0.9"), net.ParseIP("93.184.216.34"), net.ParseIP("169.254.169.254")},
	}}
	e2 := NewEngine(cfg, RuleSets{}, &fakeResolver{answers: map[string][]net.IP{}}, mixed)
	ips, err := ResolveDialTarget(context.Background(), e2, "mixed.example")
	if err != nil {
		t.Fatalf("ResolveDialTarget: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "93.184.216.34" {
		t.Fatalf("dial targets = %v, want only the public address", ips)
	}
}

// --- M2: observe mode must actually observe (853 open), formal mode
// with an empty whitelist must stay shut. -----------------------------

func TestM2ObserveModeOpensDoT(t *testing.T) {
	cfg := applyTestProfile()
	cfg.ObserveOnly = true
	cfg.ClientCIDRs = nil // cold start: nothing collected yet
	out, err := RenderRules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "\t\ttcp dport 853 accept\n") {
		t.Fatalf("observe mode must accept 853 from all sources:\n%s", out)
	}
	if strings.Contains(out, "tcp dport 853 drop") {
		t.Fatalf("observe mode must not drop 853 (M2 regression):\n%s", out)
	}
	// Takeover works for observed sources too (otherwise the phone's
	// foreign traffic dies during the observation days): the redirect
	// carries no saddr restriction in observe mode.
	if !strings.Contains(out, "ip daddr 203.0.113.10 tcp dport != { 22, 853, 15001 }") {
		t.Fatalf("observe mode redirect must be source-unrestricted:\n%s", out)
	}
}

func TestM2FormalModeEmptyWhitelistStaysShut(t *testing.T) {
	cfg := applyTestProfile()
	cfg.ObserveOnly = false
	cfg.ClientCIDRs = nil
	out, err := RenderRules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tcp dport 853 drop") {
		t.Fatalf("formal mode with empty whitelist must drop 853:\n%s", out)
	}
	if strings.Contains(out, "redirect to") {
		t.Fatalf("formal mode with empty whitelist must not redirect:\n%s", out)
	}
}

// --- S2: rendered rules must at least parse in nft's own checker
// (semantic end-to-end proof lives in the netns drill). ---------------

func TestS2RenderedRulesPassNftCheck(t *testing.T) {
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("nft binary not available")
	}
	wl := applyTestProfile()
	obs := applyTestProfile()
	obs.ObserveOnly = true
	obs.ClientCIDRs = nil
	empty := applyTestProfile()
	empty.ClientCIDRs = nil
	for name, cfg := range map[string]ProfileConfig{"whitelist": wl, "observe": obs, "empty": empty} {
		script, err := RenderRules(cfg)
		if err != nil {
			t.Fatalf("%s: render: %v", name, err)
		}
		cmd := exec.Command("nft", "--check", "-f", "-")
		cmd.Stdin = strings.NewReader(script)
		out, err := cmd.CombinedOutput()
		if err != nil && nftCheckEnvBlocked(out, err) {
			// This environment cannot run nft at all (sandbox seccomp
			// blocks the netlink socket; the CI runner lacks
			// CAP_NET_ADMIN), so --check never reaches rule
			// validation. The netns drill
			// (scripts/cellgw-netns-check.sh) covers this for real.
			t.Skipf("nft --check blocked by environment, ruleset not validated here: %v: %s", err, out)
		}
		if err != nil {
			t.Fatalf("%s: nft --check rejected the ruleset: %v\n%s\n--- script ---\n%s", name, err, out, script)
		}
	}
}

// nftCheckEnvBlocked reports whether an `nft --check` failure is the
// environment refusing to run nft (netlink socket init, missing
// privilege) rather than nft rejecting the ruleset itself. Rule
// rejections are syntax/semantic errors ("Error: syntax error,
// unexpected …") and must still fail the test — only the known
// environment/permission signatures skip. (v0.25.1 CI went red because
// the runner's permission error did not contain the one sandbox
// string this used to match.)
func nftCheckEnvBlocked(out []byte, err error) bool {
	if err == nil {
		return false
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		// The binary could not even be started (missing helper,
		// exec format, fork limits) — environment, not rules.
		return true
	}
	s := strings.ToLower(string(out))
	for _, frag := range []string{
		"unable to initialize netlink",
		"cannot open netlink",
		"netlink socket",
		"operation not permitted",
		"permission denied",
		"protocol not supported",
		"you must be root",
		"must be root",
	} {
		if strings.Contains(s, frag) {
			return true
		}
	}
	return false
}

func TestNftCheckEnvBlockedClassification(t *testing.T) {
	exitErr := &exec.ExitError{}
	envOuts := []string{
		"Unable to initialize Netlink socket: Operation not permitted",
		"Operation not permitted (you must be root or net admin)",
		"Cannot open netlink socket: Protocol not supported",
		"Permission denied",
	}
	for _, o := range envOuts {
		if !nftCheckEnvBlocked([]byte(o), exitErr) {
			t.Errorf("output %q should classify as environment-blocked", o)
		}
	}
	ruleOuts := []string{
		"/dev/stdin:1:1-2: Error: syntax error, unexpected string",
		"Error: No such file or directory; did you mean chain ‘x’?",
	}
	for _, o := range ruleOuts {
		if nftCheckEnvBlocked([]byte(o), exitErr) {
			t.Errorf("output %q is a genuine ruleset rejection and must NOT skip", o)
		}
	}
	if nftCheckEnvBlocked([]byte("anything"), nil) {
		t.Error("nil error must never classify as blocked")
	}
}

// --- M5: the takeover proxy re-checks the source whitelist itself. ----

type stubConn struct{ remote net.Addr }

func (c stubConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c stubConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c stubConn) Close() error                     { return nil }
func (c stubConn) LocalAddr() net.Addr              { return c.remote }
func (c stubConn) RemoteAddr() net.Addr             { return c.remote }
func (c stubConn) SetDeadline(time.Time) error      { return nil }
func (c stubConn) SetReadDeadline(time.Time) error  { return nil }
func (c stubConn) SetWriteDeadline(time.Time) error { return nil }

func TestM5ProxyRefusesNonWhitelistedSource(t *testing.T) {
	e, _, _ := testEngine() // whitelist 100.64.0.0/10
	exitCalled := false
	p := NewProxy(e.cfg, e, func() ExitDialer {
		exitCalled = true
		return NewDirectDialer()
	})
	portCalled := false
	p.originalPort = func(net.Conn) (int, error) {
		portCalled = true
		return 0, errors.New("stop here")
	}
	// Stranger source: refused at the whitelist re-check, before any
	// port recovery / sniffing / dialing happens.
	p.handle(stubConn{remote: &net.TCPAddr{IP: net.ParseIP("8.8.8.8"), Port: 40000}})
	if portCalled || exitCalled {
		t.Fatal("non-whitelisted source got past the proxy whitelist re-check (M5 regression)")
	}
	// Whitelisted source: passes the re-check and reaches port recovery.
	p.handle(stubConn{remote: &net.TCPAddr{IP: net.ParseIP("100.64.7.9"), Port: 40000}})
	if !portCalled {
		t.Fatal("whitelisted source never reached port recovery")
	}
}

// --- L1: per-source query rate limit + takeover concurrency caps. -----

func TestL1QueryRateLimit(t *testing.T) {
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.ClientCIDRs = []string{"100.64.0.0/10"}
	cfg.CertFile, cfg.KeyFile = "x", "y"
	cfg.QueryRatePerSec = 5
	cfg.QueryBurst = 5
	cn := &fakeResolver{answers: map[string][]net.IP{"www.baidu.com": {net.ParseIP("110.242.68.3")}}}
	e := NewEngine(cfg, RuleSets{GeositeCN: NewDomainSet("baidu.com")}, cn, &fakeResolver{answers: map[string][]net.IP{}})
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if resp := e.Decide(ctx, queryA("www.baidu.com"), clientIP); resp.Rcode != dns.RcodeSuccess {
			t.Fatalf("query %d within burst refused: rcode %d", i+1, resp.Rcode)
		}
	}
	resp := e.Decide(ctx, queryA("www.baidu.com"), clientIP)
	if resp.Rcode != dns.RcodeRefused {
		t.Fatalf("over-rate query rcode = %d, want REFUSED", resp.Rcode)
	}
	if got := e.Counters.Snapshot().RateLimited; got < 1 {
		t.Fatalf("RateLimited counter = %d, want >= 1", got)
	}
	// A different source has its own bucket and is unaffected.
	if resp := e.Decide(ctx, queryA("www.baidu.com"), net.ParseIP("100.64.8.9")); resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("other source refused: rcode %d", resp.Rcode)
	}
}

func TestL1TakeoverPerSourceCap(t *testing.T) {
	e, _, _ := testEngine()
	cfg := e.cfg
	cfg.MaxConnsPerSource = 2
	p := NewProxy(cfg, e, func() ExitDialer { return NewDirectDialer() })
	ip := net.ParseIP("100.64.7.9")
	if !p.acquireSource(ip) || !p.acquireSource(ip) {
		t.Fatal("first two acquisitions must succeed")
	}
	if p.acquireSource(ip) {
		t.Fatal("third acquisition over the per-source cap must fail")
	}
	p.releaseSource(ip)
	if !p.acquireSource(ip) {
		t.Fatal("acquisition after release must succeed")
	}
}

// --- L3: upstream failover + CN-outage fallback. -----------------------

type errResolver struct{ err error }

func (r errResolver) Exchange(context.Context, *dns.Msg, net.IP) (*dns.Msg, error) {
	return nil, r.err
}

func TestL3FailoverResolver(t *testing.T) {
	backup := &fakeResolver{answers: map[string][]net.IP{"example.com": {net.ParseIP("93.184.216.34")}}}
	r := NewFailoverResolver(errResolver{err: errors.New("primary down")}, backup)
	resp, err := r.Exchange(context.Background(), queryA("example.com"), nil)
	if err != nil {
		t.Fatalf("failover exchange: %v", err)
	}
	if ip := firstA(resp); ip == nil || ip.String() != "93.184.216.34" {
		t.Fatalf("failover answer = %v, want backup's 93.184.216.34", ip)
	}
	// Healthy primary: backup untouched.
	primary := &fakeResolver{answers: map[string][]net.IP{"example.com": {net.ParseIP("93.184.216.35")}}}
	r2 := NewFailoverResolver(primary, backup)
	resp, err = r2.Exchange(context.Background(), queryA("example.com"), nil)
	if err != nil || firstA(resp).String() != "93.184.216.35" {
		t.Fatalf("primary answer = %v, %v; want primary's", firstA(resp), err)
	}
	if backup.calls != 1 {
		t.Fatalf("backup calls = %d, want still 1 (healthy primary must not consult backup)", backup.calls)
	}
}

func TestL3CNDownFallsBackToForeignAnswer(t *testing.T) {
	cfg := DefaultProfile()
	cfg.Domain = "gw.example.com"
	cfg.GatewayIP = "203.0.113.7"
	cfg.ClientCIDRs = []string{"100.64.0.0/10"}
	cfg.CertFile, cfg.KeyFile = "x", "y"
	foreign := &fakeResolver{answers: map[string][]net.IP{"www.baidu.com": {net.ParseIP("110.242.68.3")}}}
	e := NewEngine(cfg, RuleSets{GeositeCN: NewDomainSet("baidu.com")}, errResolver{err: errors.New("doh down")}, foreign)
	resp := e.Decide(context.Background(), queryA("www.baidu.com"), clientIP)
	if resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("CN outage: rcode = %d, want success via foreign fallback (L3 regression: SERVFAIL)", resp.Rcode)
	}
	if ip := firstA(resp); ip == nil || ip.String() != "110.242.68.3" {
		t.Fatalf("CN outage answer = %v, want 110.242.68.3", ip)
	}
}

// --- L10 (fixed opportunistically, it blocked -race): StartServers
// binds synchronously, so a taken DoT port is an immediate error, not
// a 50ms race the old code could lose on a slow machine. -------------

func TestL10StartServersBindConflictIsImmediate(t *testing.T) {
	pki := newTestPKI(t)
	certFile, keyFile, _ := pki.leaf(t, "gw.test")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := DefaultProfile()
	cfg.Domain = "gw.test"
	cfg.GatewayIP = "127.0.0.1"
	cfg.ClientCIDRs = []string{"127.0.0.0/8"}
	cfg.CertFile, cfg.KeyFile = certFile, keyFile
	cfg.DoTAddr = ln.Addr().String() // occupied
	e := NewEngine(cfg, RuleSets{}, nil, nil)
	certs := NewCertStore(certFile, keyFile)
	if _, err := e.StartServers(certs.TLSConfig()); err == nil {
		t.Fatal("StartServers on an occupied port must return an error immediately (L10 regression)")
	}
}

// --- M4: the restore control file reaches the exit state machine. -----

type errDialer struct{}

func (errDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("exit down")
}
func (errDialer) Kind() string { return "err-exit" }

func TestM4RestoreViaControlFile(t *testing.T) {
	dir := t.TempDir()
	em := NewExitManager(errDialer{})
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_ = em.ProbeOnce(ctx)
		em.noteFailure(3)
	}
	if st := em.State(); !st.FellBack || st.ActiveKind != ExitDirect {
		t.Fatalf("setup: probe state = %+v, want latched fallback to direct", st)
	}
	svc := &Service{cfg: NodeConfig{WorkDir: dir}, exits: em}
	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.watchRestoreRequests(cctx)
	if err := RequestRestore(dir); err != nil {
		t.Fatalf("RequestRestore: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st := em.State(); !st.FellBack && st.ActiveKind == "err-exit" {
			return // restored to the configured exit
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("control file never restored the exit; state = %+v", em.State())
}
