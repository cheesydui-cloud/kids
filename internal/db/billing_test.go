package db

import "testing"

func TestBillingRateMilliBackfill(t *testing.T) {
	if RateMilli(1.5) != 1500 {
		t.Fatalf("1.5 -> %d", RateMilli(1.5))
	}
	if RateMilli(0) != 1000 {
		t.Fatalf("0 -> %d", RateMilli(0))
	}
	d := openTestDB(t)
	uid := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET billing_rate_milli=1500 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	u, err := GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if u.BillingRateMilli != 1500 || u.BillingRate != 1.5 {
		t.Fatalf("milli=%d rate=%v", u.BillingRateMilli, u.BillingRate)
	}
}

func TestCycleRawBackfill(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "line")
	if err := GrantNode(d, uid, nid, 1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE user_nodes SET cycle_raw=80 WHERE user_id=?`, uid); err != nil {
		t.Fatal(err)
	}
	g, err := GetNodeGrant(d, uid, nid)
	if err != nil {
		t.Fatal(err)
	}
	if g.CycleRaw != 80 {
		t.Fatalf("cycle_raw = %d", g.CycleRaw)
	}
}

func TestChargeBilledCarry(t *testing.T) {
	var carry int64
	var sum int64
	for i := 0; i < 3; i++ {
		billed, next := ChargeBilled(1, 1500, carry)
		carry = next
		sum += billed
	}
	// 3 * 1.5 = 4.5, half away from zero → 5. The last remainder is -500
	// because the third batch rounded up.
	if sum != 5 || carry != -500 {
		t.Fatalf("sum=%d carry=%d, want 5 and -500", sum, carry)
	}
	billed, next := ChargeBilled(1, 1500, carry)
	if billed != 1 || next != 0 {
		t.Fatalf("after half, billed=%d carry=%d", billed, next)
	}
}
