package db

import "testing"

// The legacy batch writers are no-ops: those columns are gone. Today's raw
// volume is written by AddUserDailyTraffic onto the hourly ledger.
func TestUpdateUserTrafficBatchChunks(t *testing.T) {
	d := openTestDB(t)
	prev := counterBatchChunk
	counterBatchChunk = 2
	t.Cleanup(func() { counterBatchChunk = prev })

	ids := make([]int64, 3)
	rows := make([]UserTrafficUpdate, 3)
	for i := range ids {
		ids[i] = createTestUser(t, d)
		delta := int64(10 * (i + 1))
		rows[i] = UserTrafficUpdate{UserID: ids[i], Cycle: delta, Total: delta, Up: delta, Down: delta / 2, Raw: delta + delta/2}
	}
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := UpdateUserTrafficBatch(tx, rows); err != nil {
		t.Fatal(err)
	}
	if err := AddUserDailyTrafficBatch(tx, rows); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		u, err := GetUserByID(d, id)
		if err != nil {
			t.Fatal(err)
		}
		if u.TrafficUsedBytes != 0 || u.TotalTrafficUsedBytes != 0 || u.TrafficUpBytes != 0 {
			t.Fatalf("user %d counters moved without a ledger write: used=%d up=%d", id, u.TrafficUsedBytes, u.TrafficUpBytes)
		}
		// 10+5, 20+10, 30+15. Raw is preferred over Cycle.
		want := int64(15 * (i + 1))
		if err := AddUserDailyTraffic(d, id, want); err != nil {
			t.Fatal(err)
		}
		got, err := TodayUserTrafficBytes(d, id)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("user %d today raw = %d, want %d", id, got, want)
		}
	}
}
