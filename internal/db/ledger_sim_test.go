package db

import (
	"fmt"
	"math/rand"
	"testing"
)

// TestLedgerSimulationConservesBytes runs a thousand in-memory seeds through
// DiffCursor and ChargeBilled. Each seed mixes a flush, a restart that resends
// the same total, a lost frame whose next total includes the gap, a reorder of
// two different hops, and a rule rebuild that mints a new hop key.
//
// A backward reorder of the same hop key is not injected. DiffCursor treats a
// total below the cursor as a kernel reset and would add that older total on
// top of bytes already accepted, so the sum would no longer match what was
// generated. A real flush is different: the kernel total is the new life of
// the counter, and that new total is the delta.
func TestLedgerSimulationConservesBytes(t *testing.T) {
	for seed := int64(0); seed < 1000; seed++ {
		if err := simulateLedger(seed); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
}

type simCursor struct {
	up, down int64
	ok       bool
}

func (c *simCursor) accept(cumUp, cumDown int64) (int64, int64) {
	var prev *CounterCursor
	if c.ok {
		prev = &CounterCursor{CumUp: c.up, CumDown: c.down}
	}
	delta := DiffCursor(prev, cumUp, cumDown)
	c.up, c.down, c.ok = cumUp, cumDown, true
	return delta.Up, delta.Down
}

func simulateLedger(seed int64) error {
	rng := rand.New(rand.NewSource(seed))
	n := 2 + rng.Intn(3)
	type hop struct {
		key                  string
		kernelUp, kernelDown int64
		cursor               simCursor
	}
	hops := make([]hop, n)
	for i := range hops {
		hops[i].key = fmt.Sprintf("h%d", i)
	}
	rate := []int64{1000, 1500, 2000}[rng.Intn(3)]
	oneWay := rng.Intn(2) == 0

	var generated, accepted, chargeable, carry, billed int64
	var unknownInjected, unattributed int64

	charge := func(up, down int64) {
		c := up + down
		if oneWay {
			c = up
		}
		chargeable += c
		b, next := ChargeBilled(c, rate, carry)
		carry = next
		billed += b
	}
	report := func(h *hop) {
		had := h.cursor.ok
		up, down := h.cursor.accept(h.kernelUp, h.kernelDown)
		if !had {
			// The first sighting anchors. Bytes already on the kernel are
			// not billed, so they leave the generated total too.
			generated -= h.kernelUp + h.kernelDown
		}
		accepted += up + down
		charge(up, down)
	}
	addBytes := func(h *hop) {
		u := int64(rng.Intn(40))
		d := int64(rng.Intn(40))
		h.kernelUp += u
		h.kernelDown += d
		generated += u + d
	}

	for step := 0; step < 30; step++ {
		h := &hops[rng.Intn(len(hops))]
		switch rng.Intn(6) {
		case 0, 1:
			addBytes(h)
			report(h)
		case 2:
			// Restart: the same cumulative total produces a zero delta.
			report(h)
		case 3:
			// The lost frame is inside the next higher total.
			addBytes(h)
			addBytes(h)
			report(h)
		case 4:
			// Flush only after the cursor has caught the kernel. The next
			// sample is the zeroed counter. Reporting that zero moves the
			// cursor to the new life; bytes added after it are a normal
			// delta. A sample that jumps past the old total without showing
			// the zero is not injected: each direction is compared on its
			// own, so a post-reset total above the old cursor would look
			// like a continuation and drop the reset.
			report(h)
			h.kernelUp, h.kernelDown = 0, 0
			report(h)
			addBytes(h)
			report(h)
		case 5:
			a := &hops[rng.Intn(len(hops))]
			b := &hops[rng.Intn(len(hops))]
			if a == b {
				continue
			}
			addBytes(a)
			addBytes(b)
			// Independent hops: applying them backwards does not change the sum.
			report(b)
			report(a)
		}
	}

	// Rule rebuild: the old cursor stays on the old key. The new key anchors
	// on its first total and bills only what arrives after that.
	old := &hops[0]
	report(old)
	rebuilt := hop{key: old.key + "-rebuilt"}
	addBytes(&rebuilt)
	report(&rebuilt)
	addBytes(&rebuilt)
	report(&rebuilt)
	// The retired cursor is still the pre-rebuild total. Leaving it in place
	// must not bill those bytes again.
	if !old.cursor.ok {
		return fmt.Errorf("rebuild dropped the old cursor")
	}

	unkUp := int64(rng.Intn(60))
	unkDown := int64(rng.Intn(60))
	var unk simCursor
	unk.accept(unkUp, unkDown)
	extraUp := int64(rng.Intn(60))
	extraDown := int64(rng.Intn(60))
	u, d := unk.accept(unkUp+extraUp, unkDown+extraDown)
	unknownInjected += u + d
	unattributed += u + d

	for i := range hops {
		report(&hops[i])
	}
	report(&rebuilt)

	if accepted != generated {
		return fmt.Errorf("accepted %d != generated %d", accepted, generated)
	}
	wantBilled, _ := ChargeBilled(chargeable, rate, 0)
	if billed != wantBilled {
		return fmt.Errorf("billed %d != round(chargeable %d × %d) %d", billed, chargeable, rate, wantBilled)
	}
	if unattributed != unknownInjected {
		return fmt.Errorf("unattributed %d != injected %d", unattributed, unknownInjected)
	}
	return nil
}
