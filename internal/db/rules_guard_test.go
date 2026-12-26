package db

import (
	"database/sql"
	"testing"
)

// Materialization (RegenerateRule) is the funnel every rule write path
// crosses — including the agent-WS handlers that bypass HTTP save
// validation — so the destination guard is enforced there too, tiered
// by the rule owner's role (audit A1).
func TestRegenerateRuleExitGuard(t *testing.T) {
	d := openTestDB(t)
	n := createTestNode(t, d, "edge")
	if err := UpdateNodeRelayHost(d, n, "203.0.113.1"); err != nil {
		t.Fatal(err)
	}
	userID := createTestUser(t, d)
	adminID, err := CreateUser(d, "guard-admin", "hash", "admin")
	if err != nil {
		t.Fatal(err)
	}

	try := func(owner sql.NullInt64, exit string) error {
		tx, err := d.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		r := &Rule{NodeID: n, OwnerID: owner, Name: "g", Proto: "tcp", ExitHost: exit, ExitPort: 443}
		id, err := CreateRule(tx, r)
		if err != nil {
			return err
		}
		r.ID = id
		_, _, _, err = RegenerateRule(tx, r, []HopInput{{NodeID: n}}, nil)
		return err
	}

	user := sql.NullInt64{Int64: userID, Valid: true}
	admin := sql.NullInt64{Int64: adminID, Valid: true}
	none := sql.NullInt64{}

	// Loopback / metadata: refused for everyone, incl. no-owner rules.
	for _, exit := range []string{"127.0.0.1", "169.254.169.254", "0.0.0.0"} {
		if err := try(user, exit); err == nil {
			t.Errorf("user exit %s must be refused", exit)
		}
		if err := try(admin, exit); err == nil {
			t.Errorf("admin exit %s must be refused", exit)
		}
		if err := try(none, exit); err == nil {
			t.Errorf("ownerless exit %s must be refused", exit)
		}
	}
	// Private: user and ownerless refused, admin allowed.
	if err := try(user, "192.168.10.1"); err == nil {
		t.Error("user private exit must be refused")
	}
	if err := try(none, "192.168.10.1"); err == nil {
		t.Error("ownerless private exit must be refused")
	}
	if err := try(admin, "192.168.10.1"); err != nil {
		t.Errorf("admin private exit must pass: %v", err)
	}
	// Public: everyone passes.
	if err := try(user, "203.0.113.9"); err != nil {
		t.Errorf("user public exit must pass: %v", err)
	}
}
