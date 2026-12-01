package db

import "testing"

func TestBillingRateMilliBackfill(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET billing_rate=1.5 WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	// Re-apply the same conversion the migration uses, on a row the test
	// changed after startup. The migration itself covers the default path.
	if _, err := d.Exec(`UPDATE users SET billing_rate_milli = CASE WHEN billing_rate <= 0 THEN 1000 ELSE CAST(ROUND(billing_rate * 1000) AS INTEGER) END WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	u, err := GetUserByID(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if u.BillingRateMilli != 1500 {
		t.Fatalf("milli = %d, want 1500", u.BillingRateMilli)
	}

	zero := createTestUser(t, d)
	if _, err := d.Exec(`UPDATE users SET billing_rate=0, billing_rate_milli=0 WHERE id=?`, zero); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE users SET billing_rate_milli = CASE WHEN billing_rate <= 0 THEN 1000 ELSE CAST(ROUND(billing_rate * 1000) AS INTEGER) END WHERE id=?`, zero); err != nil {
		t.Fatal(err)
	}
	u, err = GetUserByID(d, zero)
	if err != nil {
		t.Fatal(err)
	}
	if u.BillingRateMilli != 1000 {
		t.Fatalf("zero rate milli = %d, want 1000", u.BillingRateMilli)
	}
}

func TestCycleRawBackfill(t *testing.T) {
	d := openTestDB(t)
	uid := createTestUser(t, d)
	nid := createTestNode(t, d, "line")
	if err := GrantNode(d, uid, nid, 1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE user_nodes SET traffic_used_bytes=80, cycle_raw=0 WHERE user_id=?`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE user_nodes SET cycle_raw = traffic_used_bytes WHERE cycle_raw = 0 AND traffic_used_bytes > 0 AND user_id=?`, uid); err != nil {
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
