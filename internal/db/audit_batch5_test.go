package db

import (
	"strings"
	"testing"
	"time"
)

// Audit C3: cellgw config + enabled are one atomic document now;
// legacy two-key rows still read correctly.
func TestCellgwConfigSingleDoc(t *testing.T) {
	d := openTestDB(t)
	if err := SetCellgwConfig(d, 7, true, `{"profiles":[]}`); err != nil {
		t.Fatal(err)
	}
	en, raw, err := GetCellgwConfig(d, 7)
	if err != nil || !en || raw != `{"profiles":[]}` {
		t.Fatalf("roundtrip: en=%v raw=%q err=%v", en, raw, err)
	}
	// The stored value is the wrapper document, not the bare config.
	stored, err := GetSettingSecret(d, cellgwConfigKey(7))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, `"enabled":true`) || !strings.Contains(stored, `"config":`) {
		t.Fatalf("stored value is not the single wrapper doc: %s", stored)
	}
	// Legacy shape: bare config + separate enabled key.
	if err := SetSettingSecret(d, cellgwConfigKey(8), `{"profiles":[1]}`); err != nil {
		t.Fatal(err)
	}
	if err := SetSetting(d, cellgwEnabledKey(8), "1"); err != nil {
		t.Fatal(err)
	}
	en, raw, err = GetCellgwConfig(d, 8)
	if err != nil || !en || raw != `{"profiles":[1]}` {
		t.Fatalf("legacy read: en=%v raw=%q err=%v", en, raw, err)
	}
	// An explicitly disabled wrapper (enabled:false, empty config)
	// must not fall through to the legacy path.
	if err := SetCellgwConfig(d, 9, false, ""); err != nil {
		t.Fatal(err)
	}
	en, raw, err = GetCellgwConfig(d, 9)
	if err != nil || en || raw != "" {
		t.Fatalf("disabled wrapper: en=%v raw=%q err=%v", en, raw, err)
	}
}

// Audit C2: duplicate open requests are closed by the conversion
// pass and the partial unique index then keeps it that way.
func TestUserRequestsDedupe(t *testing.T) {
	d := openTestDB(t)
	uid, err := CreateUser(d, "requser", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy database: drop the index, insert duplicates.
	if _, err := d.Exec(`DROP INDEX IF EXISTS idx_user_requests_open_unique`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := d.Exec(`INSERT INTO user_requests(user_id, kind, note, status, created_at) VALUES(?,'renew','','open',?)`, uid, now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := DedupeOpenUserRequests(d); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := d.QueryRow(`SELECT COUNT(*) FROM user_requests WHERE user_id=? AND status='open'`, uid).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if open != 1 {
		t.Fatalf("open duplicates after dedupe = %d, want 1", open)
	}
	// The index now refuses a second open row outright.
	if _, err := d.Exec(`INSERT INTO user_requests(user_id, kind, note, status, created_at) VALUES(?,'renew','','open',?)`, uid, now()); err == nil {
		t.Fatal("unique index must refuse a second open request")
	}
	// And CreateUserRequest returns the existing open one.
	row, existed, err := CreateUserRequest(d, uid, RequestRenew, "")
	if err != nil || !existed || row == nil {
		t.Fatalf("CreateUserRequest = %v, %v, %v", row, existed, err)
	}
}

// Audit C7: an expired API token no longer authenticates; a live one
// still does.
func TestAPITokenExpiry(t *testing.T) {
	d := openTestDB(t)
	uid, err := CreateUser(d, "tokuser", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	past, err := CreateAPITokenWithExpiry(d, uid, time.Now().Add(-time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := GetUserByAPIToken(d, past); err == nil {
		t.Fatal("expired token must not authenticate")
	}
	// One token per user in this schema: replace it with a live one.
	if err := DeleteAPIToken(d, uid); err != nil {
		t.Fatal(err)
	}
	future, err := CreateAPITokenWithExpiry(d, uid, time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := GetUserByAPIToken(d, future); err != nil {
		t.Fatalf("live token must authenticate: %v", err)
	}
	got, err := GetAPITokenByUser(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExpiresAt == 0 {
		t.Fatal("expiry must be stored on the token row")
	}
}
