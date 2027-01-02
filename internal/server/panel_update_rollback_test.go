package server

import (
	"os"
	"path/filepath"
	"testing"
)

// D5: a pending panel update that never becomes healthy is rolled back
// to the .prev binary on the third start; healthy starts clear both.
func TestPanelUpdateRollbackRestoresPrevOnThirdStart(t *testing.T) {
	dir := t.TempDir()
	prevDir := panelUpdateDir
	panelUpdateDir = dir
	t.Cleanup(func() { panelUpdateDir = prevDir })

	exe := filepath.Join(dir, "nft-server")
	if err := os.WriteFile(exe, []byte("new-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := exe + panelPrevSuffix
	if err := os.WriteFile(prev, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writePanelUpdatePending(panelUpdatePending{Exe: exe, Prev: prev, Target: "v9.9.9"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		rolled, err := CheckPanelUpdateRollback()
		if err != nil || rolled {
			t.Fatalf("start %d: rolled=%v err=%v", i, rolled, err)
		}
		got, _ := os.ReadFile(exe)
		if string(got) != "new-binary" {
			t.Fatalf("start %d replaced the binary early: %q", i, got)
		}
	}
	rolled, err := CheckPanelUpdateRollback()
	if err != nil || !rolled {
		t.Fatalf("third start: rolled=%v err=%v", rolled, err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "old-binary" {
		t.Fatalf("exe after rollback = %q, want old binary", got)
	}
	if _, err := os.Stat(panelUpdatePendingPath()); !os.IsNotExist(err) {
		t.Fatal("pending file must be gone after rollback")
	}
	st := readPanelUpdateStatus()
	if st.State != "error" || st.Target != "v9.9.9" {
		t.Fatalf("status after rollback: %+v", st)
	}
}

func TestPanelUpdateHealthyClearsPendingAndPrev(t *testing.T) {
	dir := t.TempDir()
	prevDir := panelUpdateDir
	panelUpdateDir = dir
	t.Cleanup(func() { panelUpdateDir = prevDir })

	exe := filepath.Join(dir, "nft-server")
	prev := exe + panelPrevSuffix
	_ = os.WriteFile(exe, []byte("new"), 0o755)
	_ = os.WriteFile(prev, []byte("old"), 0o755)
	if err := writePanelUpdatePending(panelUpdatePending{Exe: exe, Prev: prev, Target: "v9.9.9"}); err != nil {
		t.Fatal(err)
	}
	MarkPanelUpdateHealthy()
	if _, err := os.Stat(panelUpdatePendingPath()); !os.IsNotExist(err) {
		t.Fatal("pending must be cleared once healthy")
	}
	if _, err := os.Stat(prev); !os.IsNotExist(err) {
		t.Fatal(".prev must be removed once healthy")
	}
	// And a later start must not count or roll anything back.
	if rolled, err := CheckPanelUpdateRollback(); err != nil || rolled {
		t.Fatalf("after healthy: rolled=%v err=%v", rolled, err)
	}
}

// D5 (replace path): replacing the binary keeps the old one at .prev.
func TestReplaceExecutableKeepsPrev(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "nft-server")
	if err := os.WriteFile(dest, []byte("previous-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceExecutable(dest, []byte("fresh-binary")); err != nil {
		t.Fatal(err)
	}
	prev, err := os.ReadFile(dest + panelPrevSuffix)
	if err != nil {
		t.Fatal(err)
	}
	if string(prev) != "previous-binary" {
		t.Fatalf(".prev = %q", prev)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != "fresh-binary" {
		t.Fatalf("dest = %q", got)
	}
}
