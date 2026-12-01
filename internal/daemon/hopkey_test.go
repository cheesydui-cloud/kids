package daemon

import (
	"context"
	"path/filepath"
	"testing"

	"nft/internal/forward"
	"nft/internal/nft"
)

func TestSnapshotCountersDoesNotAdvanceCursor(t *testing.T) {
	fake := &fakeDataplane{}
	d := newTestDaemon(t)
	d.dp = fake
	d.installHopKeys(map[string]string{"tcp/1": "abcabcabcabcabca"})
	d.lastCounters = map[string][2]int64{"tcp/1": {3, 1}}
	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 1, BytesUp: 10, BytesDown: 4}}

	snap, err := d.snapshotCounters()
	if err != nil {
		t.Fatal(err)
	}
	if d.lastCounters["tcp/1"] != [2]int64{3, 1} {
		t.Fatalf("snapshot moved the cursor to %v", d.lastCounters["tcp/1"])
	}
	if len(snap.Samples) != 1 || snap.Samples[0].HopKey != "abcabcabcabcabca" || snap.Samples[0].CumUp == nil || *snap.Samples[0].CumUp != 10 || *snap.Samples[0].CumDown != 4 {
		t.Fatalf("snapshot = %+v", snap.Samples)
	}
	if snap.Samples[0].BytesUp != 0 || snap.Samples[0].BytesDown != 0 {
		t.Fatalf("snapshot carried a delta: %+v", snap.Samples[0])
	}
	again, err := d.snapshotCounters()
	if err != nil {
		t.Fatal(err)
	}
	if d.lastCounters["tcp/1"] != [2]int64{3, 1} || again.Samples[0].CumUp == nil || *again.Samples[0].CumUp != 10 {
		t.Fatalf("second snapshot cursor=%v sample=%+v", d.lastCounters["tcp/1"], again.Samples)
	}
}

func TestPreFlushSampleKeepsOldHopKey(t *testing.T) {
	fake := &fakeDataplane{}
	d := newTestDaemon(t)
	d.dp = fake
	d.installHopKeys(map[string]string{"tcp/12000": "oldkeyoldkeyoldk"})

	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 100, BytesDown: 40}}
	fake.afterReconcile = func() {
		fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 0, BytesDown: 0}}
	}
	next := []nft.Rule{{Proto: "tcp", SrcPort: 12000, DestIP: "10.0.0.1", DestPort: 80, HopKey: "newkeynewkeynewk"}}
	if err := d.applySerialized(context.Background(), next); err != nil {
		t.Fatal(err)
	}

	samples := d.counterSamples()
	if len(samples) != 1 {
		t.Fatalf("samples = %+v", samples)
	}
	if samples[0].HopKey != "oldkeyoldkeyoldk" || samples[0].BytesUp != 100 || samples[0].BytesDown != 40 {
		t.Fatalf("pre-flush sample = %+v, want old key and 100/40", samples[0])
	}
	if got := d.hopKeysSnapshot()["tcp/12000"]; got != "newkeynewkeynewk" {
		t.Fatalf("applied hop key = %q", got)
	}

	fake.counters = []forward.Counter{{Proto: "tcp", ListenPort: 12000, BytesUp: 7, BytesDown: 1}}
	fresh := d.counterSamples()
	if len(fresh) != 1 || fresh[0].HopKey != "newkeynewkeynewk" || fresh[0].BytesUp != 7 {
		t.Fatalf("post-flush sample = %+v", fresh)
	}
}

func TestUntaggedSampleWhenHopKeyMissing(t *testing.T) {
	fake := &fakeDataplane{}
	d := newTestDaemon(t)
	d.dp = fake
	d.installHopKeys(map[string]string{"tcp/12000": "knownkeyknownkey"})

	fake.counters = []forward.Counter{{Proto: "udp", ListenPort: 53, BytesUp: 9, BytesDown: 0}}
	samples := d.counterSamples()
	if len(samples) != 1 || samples[0].HopKey != "" {
		t.Fatalf("unknown port must stay untagged, got %+v", samples)
	}
}

func TestFailedApplyDoesNotSwapHopKeys(t *testing.T) {
	fake := &fakeDataplane{}
	d := newTestDaemon(t)
	d.dp = fake
	d.installHopKeys(map[string]string{"tcp/12000": "oldkeyoldkeyoldk"})
	fake.err = errApply

	err := d.applySerialized(context.Background(), []nft.Rule{{
		Proto: "tcp", SrcPort: 12000, DestIP: "10.0.0.1", DestPort: 80, HopKey: "newkeynewkeynewk",
	}})
	if err == nil {
		t.Fatal("expected apply error")
	}
	if got := d.hopKeysSnapshot()["tcp/12000"]; got != "oldkeyoldkeyoldk" {
		t.Fatalf("failed apply swapped hop key to %q", got)
	}
}

func TestLoadStateRestoresHopKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	meta := AgentMeta{HopKeys: map[string]string{"tcp/443": "aaaaaaaaaaaaaaaa"}}
	if err := SaveState(path, OwnerRuleset{}, meta); err != nil {
		t.Fatal(err)
	}
	_, got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.HopKeys["tcp/443"] != "aaaaaaaaaaaaaaaa" {
		t.Fatalf("restored hop keys = %+v", got.HopKeys)
	}
}

var errApply = errString("apply failed")

type errString string

func (e errString) Error() string { return string(e) }
