package db

import "testing"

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
	var dailySum int64
	if err := d.QueryRow(`SELECT COALESCE(SUM(raw_bytes),0) FROM daily_user_traffic`).Scan(&dailySum); err != nil {
		t.Fatal(err)
	}
	// 10+5 + 20+10 + 30+15 = 90. Raw is preferred over Cycle for the daily ledger.
	if dailySum != 90 {
		t.Fatalf("daily sum = %d, want 90", dailySum)
	}
	for i, id := range ids {
		u, err := GetUserByID(d, id)
		if err != nil {
			t.Fatal(err)
		}
		want := int64(10 * (i + 1))
		if u.TrafficUsedBytes != want || u.TotalTrafficUsedBytes != want {
			t.Fatalf("user %d cycle=%d lifetime=%d, want %d", id, u.TrafficUsedBytes, u.TotalTrafficUsedBytes, want)
		}
		if u.TrafficUpBytes != want || u.TotalTrafficUpBytes != want || u.TrafficDownBytes != want/2 {
			t.Fatalf("user %d directional up=%d down=%d, want %d/%d", id, u.TrafficUpBytes, u.TrafficDownBytes, want, want/2)
		}
	}
}
