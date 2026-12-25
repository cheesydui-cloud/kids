package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// v0.25.4 regression: the v0.25.2 card's buildConfig rewrote the
//「落地仓库」mode to exit_kind="singbox" before sending, keeping the
// repo entry id and an empty pasted link. The server keys repo
// resolution on exit_kind="repo", so it never ran, and validation
// rejected the save with「出口选择了「节点链接」，但链接没有填」— a repo
// exit could not be saved from the real UI at all (the v0.25.2 tests
// posted kind="repo" straight to the API and never saw this).
// The card now sends "repo" verbatim; the server additionally routes
// the old broken shape (singbox + entry id + empty link) through the
// same resolution. Both shapes are pinned here.

// TestCellgwRepoExitLegacyFrontendShapeSaved posts the exact payload
// the buggy card sent and expects a successful save whose stored
// profile is the resolved sing-box snapshot.
func TestCellgwRepoExitLegacyFrontendShapeSaved(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "repo-legacy-shape", "203.0.113.7")
	entry := mkRepoEntry(t, d, "落地甲", "ss", testSSLink)

	prof := repoBaseProfile()
	prof.ExitKind = cellgw.ExitSingBox // what the v0.25.2 card sent
	prof.ExitRepoEntryID = entry.ID
	prof.ExitRepoEntryName = entry.Name
	prof.ExitNodeLink = "" // the operator never pastes a link in repo mode
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	_, raw, err := db.GetCellgwConfig(d, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg cellgw.NodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles[0]
	if p.ExitKind != cellgw.ExitSingBox {
		t.Fatalf("stored kind = %q, want singbox snapshot", p.ExitKind)
	}
	if !strings.Contains(p.ExitNodeLink, "203.0.113.20:8388") {
		t.Fatalf("snapshot link = %q, want the repo entry's link", p.ExitNodeLink)
	}
	if p.ExitRepoEntryID != entry.ID || p.ExitRepoEntryName != "落地甲" {
		t.Fatalf("repo back-reference lost: %+v", p)
	}
	if _, err := cellgw.SingBoxConfigJSON(p.ExitNodeLink, "127.0.0.1:1080"); err != nil {
		t.Fatalf("snapshot does not convert: %v", err)
	}
}

// TestCellgwSingboxEmptyLinkStillRejected: link mode with no link and
// no repo entry must still be refused, with the pasted-link error.
func TestCellgwSingboxEmptyLinkStillRejected(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "link-empty", "203.0.113.7")

	prof := repoBaseProfile()
	prof.ExitKind = cellgw.ExitSingBox
	prof.ExitRepoEntryID = 0
	prof.ExitNodeLink = ""
	rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("save = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "节点链接") || !strings.Contains(body, "没有填") {
		t.Fatalf("error should be the Chinese pasted-link error, got %q", body)
	}
}

// TestCellgwRepoShapeDeletedEntry: both the canonical repo shape and
// the legacy frontend shape pointing at a deleted entry must fail
// with the entry-flavoured Chinese error, never the pasted-link one.
func TestCellgwRepoShapeDeletedEntry(t *testing.T) {
	d := openDB(t)
	s := newServer(t, d)
	admin := loginAsAdmin(t, d)
	n := mkCellgwNode(t, d, "repo-deleted", "203.0.113.7")

	for name, kind := range map[string]string{
		"canonical repo":  cellgw.ExitRepo,
		"legacy frontend": cellgw.ExitSingBox,
	} {
		prof := repoBaseProfile()
		prof.ExitKind = kind
		prof.ExitRepoEntryID = 999999
		prof.ExitNodeLink = ""
		rec := saveCellgwWithProfile(t, s, admin, n.ID, prof)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: save = %d %s, want 400", name, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "不存在") || !strings.Contains(body, "删除") {
			t.Fatalf("%s: error should name the missing/deleted entry, got %q", name, body)
		}
		if strings.Contains(body, "节点链接") {
			t.Fatalf("%s: error must not blame the pasted link, got %q", name, body)
		}
	}
}
