package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/wsproto"
)

// fakeCellgwNftRunner records scripts instead of touching a real
// netns, so the manager's apply/remove sequencing is testable in CI.
type fakeCellgwNftRunner struct {
	scripts []string
	err     error
}

func (f *fakeCellgwNftRunner) RunScript(script string) error {
	f.scripts = append(f.scripts, script)
	return f.err
}

func (f *fakeCellgwNftRunner) sawTableDefinition() bool {
	for _, s := range f.scripts {
		if strings.Contains(s, "table inet cellgw {") {
			return true
		}
	}
	return false
}

func newCellgwTestManager(t *testing.T, r *fakeCellgwNftRunner) *CellgwManager {
	t.Helper()
	m := NewCellgwManager(t.TempDir())
	m.exePath = "/bin/true" // child placeholder; supervisor keeps it "running"
	m.applier = &cellgw.NftApplier{
		Runner:       r,
		IsRoot:       func() bool { return true },
		NftAvailable: func() bool { return true },
	}
	return m
}

func cellgwTestPush(t *testing.T) wsproto.CellgwConfig {
	t.Helper()
	prof := cellgw.DefaultProfile()
	prof.Enabled = true
	prof.Domain = "gw.example.com"
	prof.GatewayIP = "203.0.113.10"
	prof.ClientCIDRs = []string{"203.0.113.0/24"}
	prof.CertFile = "/tmp/cert.pem"
	prof.KeyFile = "/tmp/key.pem"
	raw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	return wsproto.CellgwConfig{Enabled: true, Config: raw}
}

func TestCellgwApplySuccessAppliesTableAndStartsChild(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	m.Apply(cellgwTestPush(t))
	defer m.Stop()

	if !r.sawTableDefinition() {
		t.Fatalf("no nft apply script ran; scripts=%v", r.scripts)
	}
	m.mu.Lock()
	sup := m.sup
	applied := m.nftApplied
	m.mu.Unlock()
	if sup == nil {
		t.Fatal("child supervisor not started after successful apply")
	}
	if !applied {
		t.Fatal("nftApplied not recorded")
	}
	st := m.Status()
	if st == nil {
		t.Fatal("Status() = nil after successful apply")
	}
	var merged struct {
		Nft struct {
			Applied bool   `json:"applied"`
			Error   string `json:"error"`
		} `json:"nft"`
	}
	if err := json.Unmarshal(st.Status, &merged); err != nil {
		t.Fatalf("status JSON: %v", err)
	}
	if !merged.Nft.Applied || merged.Nft.Error != "" {
		t.Fatalf("status nft = %+v, want applied with no error", merged.Nft)
	}
}

func TestCellgwApplyBlockingConflictStartsNothing(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	m.portsFn = func() map[int]string { return map[int]string{853: "forwarding rule dns"} }

	m.Apply(cellgwTestPush(t))

	m.mu.Lock()
	sup := m.sup
	applied := m.nftApplied
	nftErr := m.nftErr
	m.mu.Unlock()
	if sup != nil {
		t.Fatal("child started despite blocking conflict")
	}
	if applied {
		t.Fatal("nftApplied set despite blocking conflict")
	}
	if !strings.Contains(nftErr, "冲突扫描未通过") {
		t.Fatalf("nftErr = %q, want conflict-scan reason", nftErr)
	}
	if r.sawTableDefinition() {
		t.Fatal("table definition ran despite blocking conflict")
	}
	st := m.Status()
	if st == nil || !strings.Contains(st.LastError, "冲突扫描未通过") {
		t.Fatalf("Status must surface the conflict, got %+v", st)
	}
}

func TestCellgwApplyNonRootFailsLoudly(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	m.applier.IsRoot = func() bool { return false }

	m.Apply(cellgwTestPush(t))

	m.mu.Lock()
	sup := m.sup
	nftErr := m.nftErr
	m.mu.Unlock()
	if sup != nil {
		t.Fatal("child started while non-root")
	}
	if !strings.Contains(nftErr, "root") {
		t.Fatalf("nftErr = %q, want root reason surfaced", nftErr)
	}
	if r.sawTableDefinition() {
		t.Fatal("table definition ran while non-root")
	}
}

func TestCellgwStopRemovesTable(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	m.Apply(cellgwTestPush(t))
	before := len(r.scripts)
	m.Stop()
	if len(r.scripts) != before+1 {
		t.Fatalf("Stop ran %d scripts, want exactly 1 remove", len(r.scripts)-before)
	}
	last := strings.TrimSpace(r.scripts[len(r.scripts)-1])
	if last != "add table inet cellgw\ndelete table inet cellgw" {
		t.Fatalf("last script = %q, want the remove pair", last)
	}
	m.mu.Lock()
	applied := m.nftApplied
	m.mu.Unlock()
	if applied {
		t.Fatal("nftApplied still set after Stop")
	}
}

func TestCellgwConfigChangeReapplies(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	m.Apply(cellgwTestPush(t))
	defer m.Stop()
	first := len(r.scripts)

	// Same config again: no re-apply, no restart.
	m.Apply(cellgwTestPush(t))
	if len(r.scripts) != first {
		t.Fatalf("unchanged config re-applied nft (%d -> %d scripts)", first, len(r.scripts))
	}

	// Changed whitelist: table must be re-rendered.
	push := cellgwTestPush(t)
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal(push.Config, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Profiles[0].ClientCIDRs = []string{"198.51.100.0/24"}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	push.Config = raw
	m.Apply(push)
	if len(r.scripts) <= first {
		t.Fatal("changed config did not re-apply nft")
	}
	last := r.scripts[len(r.scripts)-1]
	if !strings.Contains(last, "198.51.100.0/24") {
		t.Fatalf("re-applied script missing new CIDR:\n%s", last)
	}
}
