package daemon

import (
	"context"
	"errors"
	"testing"

	"nft/internal/forward"
	"nft/internal/nft"
)

// TestCounterFramesSplitEpochs (audit E1): after a flush, the pre-flush
// totals and the post-flush totals must travel as SEPARATE frames in
// order — folding them into one batch is what silently dropped the
// flushed epoch's tail at the panel.
func TestCounterFramesSplitEpochs(t *testing.T) {
	fake := &fakeDataplane{}
	d := newTestDaemon(t)
	d.dp = fake
	d.installHopKeys(map[string]string{"tcp/12000": "oldkeyoldkeyoldk"})

	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 100, BytesDown: 40}}
	fake.afterReconcile = func() {
		fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 0, BytesDown: 0}}
	}
	next := []nft.Rule{{Proto: "tcp", SrcPort: 12000, DestIP: "203.0.113.1", DestPort: 80, HopKey: "newkeynewkeynewk"}}
	if err := d.applySerialized(context.Background(), next); err != nil {
		t.Fatal(err)
	}

	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 7, BytesDown: 1}}
	frames := d.counterFrames()
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2 (pre-flush frame, then fresh frame)", len(frames))
	}
	if len(frames[0]) != 1 || frames[0][0].HopKey != "oldkeyoldkeyoldk" ||
		frames[0][0].CumUp == nil || *frames[0][0].CumUp != 100 {
		t.Fatalf("frame 0 = %+v, want the pre-flush total 100 under the old hop key", frames[0])
	}
	if len(frames[1]) != 1 || frames[1][0].HopKey != "newkeynewkeynewk" ||
		frames[1][0].CumUp == nil || *frames[1][0].CumUp != 7 {
		t.Fatalf("frame 1 = %+v, want the post-flush total 7 under the new hop key", frames[1])
	}

	// A failed send requeues the unsent frames with boundaries intact.
	d.requeueCounterFrames(frames)
	again := d.counterFrames()
	if len(again) != 2 {
		t.Fatalf("requeued frames = %d, want 2", len(again))
	}
}

// errCountersDataplane fails Counters() while letting Reconcile through.
type errCountersDataplane struct {
	fakeDataplane
}

func (f *errCountersDataplane) Counters() ([]forward.Counter, error) {
	return nil, errors.New("counters unavailable")
}

// TestApplyAbortsWhenSampleFails (audit E3): when the pre-apply counter
// sample fails, the reconcile must NOT flush (flushing zeroes the
// kernel counters and destroys the unsampled bytes) and must report
// the failure instead of success.
func TestApplyAbortsWhenSampleFails(t *testing.T) {
	fake := &errCountersDataplane{}
	d := newTestDaemon(t)
	d.dp = fake
	err := d.applySerialized(context.Background(), []nft.Rule{
		{Proto: "tcp", SrcPort: 12000, DestIP: "203.0.113.1", DestPort: 80, HopKey: "somekey12345678"},
	})
	if err == nil {
		t.Fatal("applySerialized must report the sample failure")
	}
	if len(fake.nftCalls) != 0 {
		t.Fatalf("reconcile ran %d times despite the failed sample; counters would be zeroed and lost", len(fake.nftCalls))
	}
}
