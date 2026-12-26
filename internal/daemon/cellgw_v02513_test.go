package daemon

import "testing"

// v0.25.13: a generation swap must JOIN the outgoing supervisor
// before the new child starts. Before the fix, startLocked/stopChild
// only cancelled the context and moved on, so two cellgw generations
// could overlap (and the outgoing one's sing-box grandchild was left
// behind holding the SOCKS port — the cellgw package now reaps that
// orphan on its own start path; this side guarantees the child
// processes themselves never overlap).

func TestV02513StopChildJoinsSupervisor(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	m.Apply(cellgwTestPush(t))
	m.mu.Lock()
	sup := m.sup
	m.mu.Unlock()
	if sup == nil {
		t.Fatal("no child supervisor after apply")
	}
	m.stopChild()
	select {
	case <-sup.Done():
	default:
		t.Fatal("stopChild returned before the outgoing supervisor exited")
	}
	m.Stop()
}

func TestV02513RestartRetiresPreviousGenerationFirst(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	m.Apply(cellgwTestPush(t))
	defer m.Stop()
	m.mu.Lock()
	gen1 := m.sup
	m.mu.Unlock()
	if gen1 == nil {
		t.Fatal("no child supervisor after apply")
	}
	m.startLocked()
	m.mu.Lock()
	gen2 := m.sup
	m.mu.Unlock()
	if gen2 == nil || gen2 == gen1 {
		t.Fatal("restart did not install a new supervisor")
	}
	select {
	case <-gen1.Done():
	default:
		t.Fatal("new generation started before the previous supervisor exited")
	}
}
