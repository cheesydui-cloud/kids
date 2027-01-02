package daemon

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nft/internal/nft"
	"nft/internal/wsproto"
)

// C-1 (agent side): two apply_ruleset frames arrive in panel order
// (old snapshot first, new snapshot second) but the old one's apply is
// slow. Before the fix each frame ran OnApply on its own goroutine, so
// the new snapshot could land first and the stale one overwrote it
// afterwards — the data plane ended on the OLD ruleset (a deleted rule
// kept forwarding) while the panel believed the new one was applied.
// The fix serializes applies and drops frames older than the newest
// applied one, so the final state must be the NEW snapshot.
func TestDialerOutOfOrderApplyConvergesToNewest(t *testing.T) {
	fh := newFakeHub()
	fh.onAck(wsproto.TypeHello, func(env wsproto.Envelope) wsproto.Envelope {
		ack, _ := json.Marshal(wsproto.HelloAck{NodeID: 7, Name: "edge"})
		return wsproto.Envelope{Type: wsproto.TypeHelloAck, ID: env.ID, Payload: ack}
	})
	srv := httptest.NewServer(fh.handler(t))
	defer srv.Close()

	newDone := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var completed []string
	finalRev := ""
	onApply := func(_ context.Context, rev string, _ []nft.Rule) (string, error) {
		if rev == "rev-old" {
			// Hold the old snapshot's apply open: if the new snapshot's
			// apply can run concurrently it will finish first (the bug).
			// Under serialized applies this wait just times out.
			select {
			case <-newDone:
			case <-time.After(1500 * time.Millisecond):
			}
		}
		mu.Lock()
		completed = append(completed, rev)
		finalRev = rev
		mu.Unlock()
		if rev == "rev-new" {
			once.Do(func() { close(newDone) })
		}
		return "", nil
	}

	dl := NewDialer(DialerConfig{
		URL:          "ws" + strings.TrimPrefix(srv.URL, "http") + "/",
		Token:        "tok",
		AgentVersion: "v1",
		GetState: func() (OwnerRuleset, AgentMeta) {
			return OwnerRuleset{}, AgentMeta{}
		},
		OnApply: onApply,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _, _ = dl.runOnce(ctx) }()
	waitConnected(t, dl)

	oldPayload, _ := json.Marshal(wsproto.ApplyRuleset{Rev: "rev-old", Rules: []nft.Rule{{Proto: "tcp", SrcPort: 21001, DestIP: "10.0.0.1", DestPort: 443}}})
	newPayload, _ := json.Marshal(wsproto.ApplyRuleset{Rev: "rev-new", Rules: []nft.Rule{{Proto: "tcp", SrcPort: 21002, DestIP: "10.0.0.2", DestPort: 443}}})
	if err := fh.write(wsproto.Envelope{Type: wsproto.TypeApplyRuleset, ID: "a1", Payload: oldPayload}); err != nil {
		t.Fatal(err)
	}
	if err := fh.write(wsproto.Envelope{Type: wsproto.TypeApplyRuleset, ID: "a2", Payload: newPayload}); err != nil {
		t.Fatal(err)
	}

	// Both frames must be acked OK.
	deadline := time.After(6 * time.Second)
	for acks := 0; acks < 2; {
		frames := fh.Frames()
		acks = 0
		for _, f := range frames {
			if f.Type == wsproto.TypeApplyAck {
				var ack wsproto.ApplyAck
				if err := json.Unmarshal(f.Payload, &ack); err == nil && ack.OK {
					acks++
				}
			}
		}
		if acks >= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for 2 apply acks; frames=%v completed=%v", frames, completed)
		case <-time.After(20 * time.Millisecond):
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if finalRev != "rev-new" {
		t.Fatalf("data plane converged to %q, want %q (completion order %v)", finalRev, "rev-new", completed)
	}
}

// C-6: the panel lease learned from config_update frames (dialer
// goroutine) is read by the lease loop goroutine. It must be atomic
// like panelSeen; run with -race.
func TestPanelLeaseConfigUpdateRace(t *testing.T) {
	d := newTestDaemon(t)
	dl := d.newPanelDialer()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				dl.cfg.OnConfigUpdate(4, time.Minute)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = d.effectivePanelLease()
			}
		}
	}()
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	if got := d.effectivePanelLease(); got != time.Minute {
		t.Fatalf("effectivePanelLease=%v, want 1m after config update", got)
	}
}
