package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"nft/internal/forward"
	"nft/internal/wsproto"
)

// A failed counters send must not lose the deltas: reAddCounters rewinds the
// cursor so the next sample re-reports them, and a successful send (no rollback)
// leaves the cursor advanced so unchanged counters yield nothing.
func TestCounterSamplesRollbackOnFailedSend(t *testing.T) {
	fake := &fakeDataplane{}
	d := newTestDaemon(t)
	d.dp = fake

	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 100, BytesDown: 50}}

	samples := d.counterSamples()
	if len(samples) != 1 || samples[0].BytesUp != 100 || samples[0].BytesDown != 50 {
		t.Fatalf("first sample = %+v, want up=100 down=50", samples)
	}
	if samples[0].CumUp == nil || *samples[0].CumUp != 100 || samples[0].CumDown == nil || *samples[0].CumDown != 50 {
		t.Fatalf("first sample must also carry kernel totals, got %+v", samples[0])
	}

	// Simulate a failed send: roll the deltas back.
	d.reAddCounters(samples)

	// Kernel counters unchanged → the rolled-back delta must be re-reported.
	samples2 := d.counterSamples()
	if len(samples2) != 1 || samples2[0].BytesUp != 100 || samples2[0].BytesDown != 50 {
		t.Fatalf("after rollback re-report = %+v, want up=100 down=50", samples2)
	}

	// This send "succeeds" (no rollback); with no new bytes the next poll is empty.
	if got := d.counterSamples(); len(got) != 0 {
		t.Fatalf("after commit with no new bytes, want no samples, got %+v", got)
	}
}

// interleavingDataplane blocks its first Counters() call until released,
// then reports a grown total on later calls. It models the C-2 interleave:
// a poll sampler reads a total, a flush sampler advances the cursor past
// it, and the stalled poll sampler then resumes with its stale reading.
type interleavingDataplane struct {
	fakeDataplane
	calls   atomic.Int64
	entered chan struct{}
	release chan struct{}
}

func (f *interleavingDataplane) Counters() ([]forward.Counter, error) {
	if f.calls.Add(1) == 1 {
		close(f.entered)
		<-f.release
		return []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 100, BytesDown: 0}}, nil
	}
	return []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 150, BytesDown: 0}}, nil
}

// TestConcurrentSamplesDoNotDoubleCount (audit C-2): two samplers racing
// must together account exactly the dataplane total once. Before the fix
// sampleDeltas read counters outside countersMu, so the stalled sampler's
// stale 100 was compared against the cursor the other sampler had already
// advanced to 150 and misread as a counter reset, re-reporting the whole
// 100 (total 250 for 150 real bytes).
func TestConcurrentSamplesDoNotDoubleCount(t *testing.T) {
	fake := &interleavingDataplane{entered: make(chan struct{}), release: make(chan struct{})}
	d := newTestDaemon(t)
	d.dp = fake

	aDone := make(chan []wsproto.CounterSample, 1)
	go func() {
		s, _ := d.sampleDeltas()
		aDone <- s
	}()
	<-fake.entered

	bDone := make(chan []wsproto.CounterSample, 1)
	go func() {
		s, _ := d.sampleDeltas()
		bDone <- s
	}()
	// Give B its chance to finish first (the buggy interleave). With the
	// fix B cannot read until A has committed its cursor, so it simply
	// waits and this times out harmlessly.
	var bSamples []wsproto.CounterSample
	bFinished := false
	select {
	case bSamples = <-bDone:
		bFinished = true
	case <-time.After(500 * time.Millisecond):
	}
	close(fake.release)
	aSamples := <-aDone
	if !bFinished {
		bSamples = <-bDone
	}
	var total int64
	for _, s := range aSamples {
		total += s.BytesUp
	}
	for _, s := range bSamples {
		total += s.BytesUp
	}
	if total != 150 {
		t.Fatalf("concurrent samples accounted %d bytes up, want exactly 150 (no double count)", total)
	}
}

// Bytes observed before a successful flush must be reported once on the next
// poll. A flush that zeroes kernel counters, and a reconcile that leaves
// userspace counters untouched, both report the pre-apply delta a single time.
// A failed apply rewinds that sample so the next poll reports it once, not twice.
func TestPreApplySnapshotSurvivesFlush(t *testing.T) {
	fake := &fakeDataplane{}
	d := newTestDaemon(t)
	d.dp = fake

	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 100, BytesDown: 50}}
	fake.afterReconcile = func() {
		fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 0, BytesDown: 0}}
	}
	if err := d.applySerialized(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	samples := d.counterSamples()
	if len(samples) != 1 || samples[0].BytesUp != 100 || samples[0].BytesDown != 50 {
		t.Fatalf("after flush = %+v, want up=100 down=50", samples)
	}
	if got := d.counterSamples(); len(got) != 0 {
		t.Fatalf("second poll after flush = %+v, want empty", got)
	}

	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 13000, BytesUp: 100, BytesDown: 0}}
	fake.afterReconcile = nil
	if err := d.applySerialized(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	samples = d.counterSamples()
	if len(samples) != 1 || samples[0].ListenPort != 13000 || samples[0].BytesUp != 100 {
		t.Fatalf("userspace-like = %+v, want up=100 once", samples)
	}
	if got := d.counterSamples(); len(got) != 0 {
		t.Fatalf("userspace-like second poll = %+v, want empty", got)
	}

	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 14000, BytesUp: 100, BytesDown: 0}}
	fake.err = errors.New("apply failed")
	if err := d.applySerialized(context.Background(), nil); err == nil {
		t.Fatal("expected apply error")
	}
	fake.err = nil
	samples = d.counterSamples()
	if len(samples) != 1 || samples[0].ListenPort != 14000 || samples[0].BytesUp != 100 {
		t.Fatalf("after failed apply = %+v, want up=100 once", samples)
	}
}
