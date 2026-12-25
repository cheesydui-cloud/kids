package daemon

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"nft/internal/cellgw"
)

// Regression tests for the v0.25.0 audit items M4/M6 (fixed v0.25.1).

// M6: Stop must remove the nft table even when this agent process
// never applied it (agent restarted → in-memory flag lost → the table
// from the previous incarnation must still be deleted on disable).
func TestM6StopRemovesTableEvenWhenNotAppliedHere(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	// Deliberately no Apply(): nftApplied is false, as after a restart.
	m.Stop()
	found := false
	for _, s := range r.scripts {
		if strings.TrimSpace(s) == "add table inet cellgw\ndelete table inet cellgw" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Stop without prior apply in this process must still remove the table; scripts=%v", r.scripts)
	}
}

// M6: a stale status.json must not make Status() claim the child is
// running; a fresh one still may (supervisor handle lost on restart).
func TestM6StatusFreshnessGate(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	stale := []byte(`{"running":true,"profile":"default"}`)
	if err := os.WriteFile(m.statusPath(), stale, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(m.statusPath(), old, old); err != nil {
		t.Fatal(err)
	}
	st := m.Status()
	if st == nil {
		t.Fatal("Status() = nil, want payload with running=false")
	}
	if st.Running {
		t.Fatal("stale status file (2h old) must not testify the child is running (M6 regression)")
	}

	// Fresh file: the lost-handle recovery path still works.
	if err := os.WriteFile(m.statusPath(), stale, 0o644); err != nil {
		t.Fatal(err)
	}
	st = m.Status()
	if st == nil || !st.Running {
		t.Fatalf("fresh status file should report running, got %+v", st)
	}
}

// M6: on first Status after a restart, a leftover kernel table is
// reconciled into the tracked state (so the card tells the truth and
// a later Stop knows there is something to remove).
func TestM6ReconcileLeftoverTable(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	m.applier.TableExistsFn = func() (bool, error) { return true, nil }
	st := m.Status()
	if st == nil {
		t.Fatal("Status() = nil after reconcile found a table")
	}
	var merged struct {
		Nft struct {
			Applied bool `json:"applied"`
		} `json:"nft"`
	}
	if err := json.Unmarshal(st.Status, &merged); err != nil {
		t.Fatalf("status JSON: %v", err)
	}
	if !merged.Nft.Applied {
		t.Fatalf("reconciled status nft = %+v, want applied=true", merged.Nft)
	}
	m.mu.Lock()
	applied := m.nftApplied
	m.mu.Unlock()
	if !applied {
		t.Fatal("nftApplied not reconciled")
	}
}

// M4: the manager's restore entry point drops the control file the
// child polls for.
func TestM4ManagerRestoreExitDropsControlFile(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	m.RestoreExit()
	if _, err := os.Stat(cellgw.RestoreRequestPath(m.dir)); err != nil {
		t.Fatalf("restore control file missing after RestoreExit: %v", err)
	}
}
