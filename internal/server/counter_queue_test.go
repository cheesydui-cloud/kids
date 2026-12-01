package server

import (
	"testing"

	"nft/internal/wsproto"
)

func i64p(v int64) *int64 { return &v }

func TestEnqueueKeepsLatestCumulative(t *testing.T) {
	ac := &agentConn{counterWake: make(chan struct{}, 1)}
	ac.enqueueCounters([]wsproto.CounterSample{
		{ListenPort: 12000, Proto: "tcp", HopKey: "aaaaaaaaaaaaaaaa", CumUp: i64p(100), CumDown: i64p(40), BytesUp: 100, BytesDown: 40},
		{ListenPort: 12000, Proto: "tcp", HopKey: "aaaaaaaaaaaaaaaa", CumUp: i64p(150), CumDown: i64p(40), BytesUp: 50, BytesDown: 0},
	})
	if len(ac.counterPending) != 1 {
		t.Fatalf("slots = %d, want 1", len(ac.counterPending))
	}
	got := ac.counterPending[0]
	if !got.cumulative || got.cumUp != 150 || got.cumDown != 40 || got.sumUp != 0 || got.sumDown != 0 {
		t.Fatalf("cumulative slot = %+v, want latest total and no summed delta", got)
	}
}

func TestEnqueueDoesNotMixCumulativeAndDelta(t *testing.T) {
	ac := &agentConn{counterWake: make(chan struct{}, 1)}
	ac.enqueueCounters([]wsproto.CounterSample{
		{ListenPort: 12000, Proto: "tcp", HopKey: "aaaaaaaaaaaaaaaa", BytesUp: 10, BytesDown: 1},
		{ListenPort: 12000, Proto: "tcp", HopKey: "aaaaaaaaaaaaaaaa", CumUp: i64p(10), CumDown: i64p(1), BytesUp: 10, BytesDown: 1},
	})
	if len(ac.counterPending) != 2 {
		t.Fatalf("slots = %+v, want a delta slot and a cumulative slot", ac.counterPending)
	}
	var delta, cum int
	for _, s := range ac.counterPending {
		if s.cumulative {
			cum++
			if s.cumUp != 10 || s.sumUp != 0 {
				t.Fatalf("cumulative slot summed a delta: %+v", s)
			}
		} else {
			delta++
			if s.sumUp != 10 {
				t.Fatalf("delta slot = %+v", s)
			}
		}
	}
	if delta != 1 || cum != 1 {
		t.Fatalf("delta=%d cum=%d", delta, cum)
	}
}

func TestNormalizeLegacyFrameStillSums(t *testing.T) {
	out := normalizeAccounted([]wsproto.CounterSample{
		{ListenPort: 80, Proto: "tcp", BytesUp: 4, BytesDown: 1},
		{ListenPort: 80, Proto: "tcp", BytesDelta: 6},
	})
	if len(out) != 1 || out[0].cumulative || out[0].sumUp != 10 || out[0].sumDown != 1 {
		t.Fatalf("legacy fold = %+v", out)
	}
}
