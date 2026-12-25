package cellgw

import (
	"errors"
	"strings"
	"testing"
)

// fakeNftRunner records every script it was asked to run and can be
// told to fail, so apply-sequence assertions need no real netns.
type fakeNftRunner struct {
	scripts []string
	err     error
}

func (f *fakeNftRunner) RunScript(script string) error {
	f.scripts = append(f.scripts, script)
	return f.err
}

func testApplier(r *fakeNftRunner) *NftApplier {
	return &NftApplier{
		Runner:       r,
		IsRoot:       func() bool { return true },
		NftAvailable: func() bool { return true },
	}
}

func applyTestProfile() ProfileConfig {
	p := DefaultProfile()
	p.Enabled = true
	p.Domain = "gw.example.com"
	p.GatewayIP = "203.0.113.10"
	p.ClientCIDRs = []string{"203.0.113.0/24"}
	p.CertFile = "/tmp/cert.pem"
	p.KeyFile = "/tmp/key.pem"
	return p
}

func TestNftApplyRunsRecreateSequence(t *testing.T) {
	r := &fakeNftRunner{}
	a := testApplier(r)
	warnings, err := a.Apply(applyTestProfile(), nil)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if len(r.scripts) != 1 {
		t.Fatalf("runner called %d times, want 1", len(r.scripts))
	}
	s := r.scripts[0]
	// Sequence: recreate prelude first, then the rendered table.
	add := strings.Index(s, "add table inet cellgw")
	del := strings.Index(s, "delete table inet cellgw")
	def := strings.Index(s, "table inet cellgw {")
	if !(add >= 0 && del > add && def > del) {
		t.Fatalf("script sequence wrong (add=%d del=%d def=%d):\n%s", add, del, def, s)
	}
	for _, want := range []string{"tcp dport 853 accept", "redirect to :15001", "udp dport 443 drop"} {
		if !strings.Contains(s, want) {
			t.Fatalf("script missing %q:\n%s", want, s)
		}
	}
}

func TestNftApplyWarningDoesNotBlock(t *testing.T) {
	r := &fakeNftRunner{}
	a := testApplier(r)
	existing := map[int]string{443: "forwarding rule web"}
	warnings, err := a.Apply(applyTestProfile(), existing)
	if err != nil {
		t.Fatalf("apply with warning-only conflicts: %v", err)
	}
	if len(warnings) != 1 || warnings[0].Port != 443 {
		t.Fatalf("warnings = %v, want one for 443", warnings)
	}
	if len(r.scripts) != 1 {
		t.Fatalf("runner called %d times, want 1 (warnings must not block)", len(r.scripts))
	}
}

func TestNftApplyBlockingConflictRunsNothing(t *testing.T) {
	r := &fakeNftRunner{}
	a := testApplier(r)
	existing := map[int]string{853: "forwarding rule dns"}
	_, err := a.Apply(applyTestProfile(), existing)
	if err == nil || !strings.Contains(err.Error(), "冲突扫描未通过") {
		t.Fatalf("err = %v, want conflict-scan error", err)
	}
	if len(r.scripts) != 0 {
		t.Fatalf("runner called %d times on blocking conflict, want 0", len(r.scripts))
	}
}

func TestNftApplyNonRootFailsLoudly(t *testing.T) {
	r := &fakeNftRunner{}
	a := testApplier(r)
	a.IsRoot = func() bool { return false }
	_, err := a.Apply(applyTestProfile(), nil)
	if err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("err = %v, want root error", err)
	}
	if len(r.scripts) != 0 {
		t.Fatalf("runner called while non-root")
	}
}

func TestNftApplyMissingNftFailsLoudly(t *testing.T) {
	r := &fakeNftRunner{}
	a := testApplier(r)
	a.NftAvailable = func() bool { return false }
	_, err := a.Apply(applyTestProfile(), nil)
	if err == nil || !strings.Contains(err.Error(), "未找到 nft") {
		t.Fatalf("err = %v, want nft-missing error", err)
	}
	if len(r.scripts) != 0 {
		t.Fatalf("runner called while nft missing")
	}
}

func TestNftApplyRunnerErrorPropagates(t *testing.T) {
	r := &fakeNftRunner{err: errors.New("nft -f -: exit status 1: boom")}
	a := testApplier(r)
	_, err := a.Apply(applyTestProfile(), nil)
	if err == nil || !strings.Contains(err.Error(), "应用规则失败") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want wrapped runner error", err)
	}
}

func TestNftRemoveIsIdempotentDelete(t *testing.T) {
	r := &fakeNftRunner{}
	a := testApplier(r)
	if err := a.Remove(); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if len(r.scripts) != 1 {
		t.Fatalf("runner called %d times, want 1", len(r.scripts))
	}
	s := strings.TrimSpace(r.scripts[0])
	if s != "add table inet cellgw\ndelete table inet cellgw" {
		t.Fatalf("remove script = %q, want add+delete pair only", s)
	}
}

func TestNftRemoveNonRootFailsLoudly(t *testing.T) {
	r := &fakeNftRunner{}
	a := testApplier(r)
	a.IsRoot = func() bool { return false }
	if err := a.Remove(); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("err = %v, want root error", err)
	}
	if len(r.scripts) != 0 {
		t.Fatalf("runner called while non-root")
	}
}
