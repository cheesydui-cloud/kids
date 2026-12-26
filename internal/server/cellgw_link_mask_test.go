package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// TestCellgwExitLinkMaskedAndPreserved (audit B2): the cellgw node view
// never returns the stored exit share link again — it reports
// exit_link_set instead — and saving the round-tripped (empty) link
// keeps the stored value instead of wiping it.
func TestCellgwExitLinkMaskedAndPreserved(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "mask-1", "203.0.113.7")

	prof := repoBaseProfile()
	prof.ExitKind = cellgw.ExitSingBox
	prof.ExitNodeLink = testSSLink
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != 200 {
		t.Fatalf("save with link: %d %s", rec.Code, rec.Body.String())
	}

	// GET: link masked, marker set.
	rec = doJSON(t, s, admin, "GET", fmt.Sprintf("/api/nodes/%d/cellgw", n.ID), nil)
	if rec.Code != 200 {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), testSSLink) || strings.Contains(rec.Body.String(), "203.0.113.20:8388") {
		t.Fatalf("cellgw view leaked the exit link: %s", rec.Body.String())
	}
	var view struct {
		ExitLinkSet bool `json:"exit_link_set"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.ExitLinkSet {
		t.Fatalf("exit_link_set should be true: %s", rec.Body.String())
	}

	// Round-trip save with the field empty (what the card sends after a
	// masked load): the stored link must survive.
	prof2 := repoBaseProfile()
	prof2.ExitKind = cellgw.ExitSingBox
	prof2.ExitNodeLink = ""
	rec = saveCellgwWithProfile(t, s, admin, n.ID, prof2)
	if rec.Code != 200 {
		t.Fatalf("round-trip save: %d %s", rec.Code, rec.Body.String())
	}
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Profiles) == 0 || cfg.Profiles[0].ExitNodeLink != testSSLink {
		t.Fatalf("stored link lost on round-trip save: %+v", cfg.Profiles)
	}

	// Saving a NEW link replaces the stored one.
	const newLink = "ss://YWVzLTI1Ni1nY206bmV3cGFzc3dvcmQ=@203.0.113.99:9999#new"
	prof3 := repoBaseProfile()
	prof3.ExitKind = cellgw.ExitSingBox
	prof3.ExitNodeLink = newLink
	rec = saveCellgwWithProfile(t, s, admin, n.ID, prof3)
	if rec.Code != 200 {
		t.Fatalf("replace save: %d %s", rec.Code, rec.Body.String())
	}
	_, raw, err = db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Profiles) == 0 || cfg.Profiles[0].ExitNodeLink != newLink {
		t.Fatalf("stored link not replaced: %+v", cfg.Profiles)
	}
}
