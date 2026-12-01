package db

import "testing"

func TestCursorResendIsZero(t *testing.T) {
	d := openTestDB(t)
	n := createTestNode(t, d, "cursor-node")
	const key = "aaaaaaaaaaaaaaaa"

	first, err := ApplyCursorSample(d, n, key, "tcp", 12000, 100, 40)
	if err != nil {
		t.Fatal(err)
	}
	if first.Up != 0 || first.Down != 0 || first.HadCursor || first.Discontinuity {
		t.Fatalf("first = %+v, want an anchor with zero delta", first)
	}
	grown, err := ApplyCursorSample(d, n, key, "tcp", 12000, 130, 40)
	if err != nil {
		t.Fatal(err)
	}
	if grown.Up != 30 || grown.Down != 0 || !grown.HadCursor {
		t.Fatalf("grown = %+v, want the difference after the anchor", grown)
	}
	second, err := ApplyCursorSample(d, n, key, "tcp", 12000, 130, 40)
	if err != nil {
		t.Fatal(err)
	}
	if second.Up != 0 || second.Down != 0 || !second.HadCursor || second.Discontinuity {
		t.Fatalf("resend = %+v", second)
	}
	third, err := ApplyCursorSample(d, n, key, "tcp", 12000, 130, 40)
	if err != nil {
		t.Fatal(err)
	}
	if third.Up != 0 || third.Down != 0 {
		t.Fatalf("third = %+v", third)
	}
}

func TestCursorGrowsAndResets(t *testing.T) {
	prev := &CounterCursor{CumUp: 100, CumDown: 40}
	grown := DiffCursor(prev, 130, 40)
	if grown.Up != 30 || grown.Down != 0 || grown.Discontinuity {
		t.Fatalf("grown = %+v", grown)
	}
	reset := DiffCursor(prev, 5, 1)
	if reset.Up != 5 || reset.Down != 1 || !reset.Discontinuity {
		t.Fatalf("reset = %+v", reset)
	}
}

func TestCursorRejectsEmptyKey(t *testing.T) {
	d := openTestDB(t)
	if _, err := ApplyCursorSample(d, 1, "", "tcp", 1, 1, 1); err == nil {
		t.Fatal("empty hop_key must not become a cursor")
	}
}
