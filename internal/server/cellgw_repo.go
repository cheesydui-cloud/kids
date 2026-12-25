package server

import (
	"fmt"
	"net/http"
	"strings"

	"nft/internal/cellgw"
	"nft/internal/db"
)

// --- Cellgw exit from the landing repo ----------------------------------
//
// The card's fourth exit kind, "落地仓库", lets the admin pick an
// existing landing-repo entry instead of pasting a share link. The
// mechanics are deliberately snapshot-based (stated on the card):
// at config-save time the server resolves the entry to the same share
// link the repo list shows (rewriteRepoShareURI, so CF-synced hosts
// match), verifies it converts to a sing-box outbound, snapshots it
// into ExitNodeLink and rewrites the kind to singbox. The agent sees
// an ordinary sing-box exit; later edits to the repo entry do not
// propagate until the admin saves the gateway config again.

// resolveCellgwRepoExit rewrites a profile saved with ExitKind="repo"
// into its sing-box snapshot form. Errors are operator-facing: the
// save is refused, nothing is stored half-resolved.
func (s *Server) resolveCellgwRepoExit(p *cellgw.ProfileConfig) error {
	if p.ExitRepoEntryID <= 0 {
		return fmt.Errorf("出口选了「落地仓库」但没有选择条目")
	}
	entry, err := db.GetNodeRepoEntry(s.DB, p.ExitRepoEntryID)
	if err != nil {
		return fmt.Errorf("落地仓库条目 #%d 不存在（可能已被删除），请重新选择出口", p.ExitRepoEntryID)
	}
	link := cellgwRepoEntryLink(entry)
	if link == "" {
		return fmt.Errorf("落地仓库条目「%s」没有分享链接，无法用作蜂窝网关出口", entry.Name)
	}
	if _, err := cellgw.SingBoxConfigJSON(link, "127.0.0.1:1080"); err != nil {
		return fmt.Errorf("落地仓库条目「%s」的链接无法用作网关出口：%s", entry.Name, cellgwLinkErrorCN(err))
	}
	p.ExitNodeLink = link
	p.ExitRepoEntryName = entry.Name
	p.ExitKind = cellgw.ExitSingBox
	return nil
}

// resolveCellgwRepoExits applies the save path's repo handling to a
// whole document: the legacy singbox+entry-id shape (v0.25.2 card,
// see the v0.25.4 fix) is rewritten to repo, and every repo profile
// is resolved to its sing-box snapshot. Used by BOTH the save handler
// and the precheck handler — the precheck must probe the document the
// agent would actually run, not the card's unresolved form shape
// (whose empty link made the agent report「出口链接还没填」even right
// after a successful save; found by the v0.25.5 full-path drill).
func (s *Server) resolveCellgwRepoExits(cfg *cellgw.NodeConfig) error {
	for i := range cfg.Profiles {
		if cfg.Profiles[i].ExitKind == cellgw.ExitSingBox &&
			cfg.Profiles[i].ExitRepoEntryID > 0 &&
			cfg.Profiles[i].ExitNodeLink == "" {
			cfg.Profiles[i].ExitKind = cellgw.ExitRepo
		}
		if cfg.Profiles[i].ExitKind == cellgw.ExitRepo {
			if err := s.resolveCellgwRepoExit(&cfg.Profiles[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// cellgwRepoEntryLink renders the entry's effective share link the
// same way the repo list API does (CF record host wins over raw host).
func cellgwRepoEntryLink(e db.NodeRepoEntry) string {
	return rewriteRepoShareURI(e.URI, e.Name, repoShareHost(e.Host, e.CFRecordName), e.Port)
}

type cellgwRepoExitView struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Protocol  string `json:"protocol"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	GroupName string `json:"group_name,omitempty"`
	Usable    bool   `json:"usable"`
	Reason    string `json:"reason,omitempty"`
}

// apiCellgwRepoExits lists landing-repo entries for the card's exit
// picker, each pre-checked for convertibility so unusable entries can
// be shown greyed with the reason instead of failing at save time.
func (s *Server) apiCellgwRepoExits(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if _, err := db.GetNode(s.DB, id); err != nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	list, err := db.ListNodeRepo(s.DB)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]cellgwRepoExitView, 0, len(list))
	for _, e := range list {
		v := cellgwRepoExitView{
			ID: e.ID, Name: e.Name, Protocol: e.Protocol,
			Host: e.Host, Port: e.Port, GroupName: e.GroupName,
		}
		link := cellgwRepoEntryLink(e)
		switch {
		case strings.TrimSpace(e.URI) == "" || link == "":
			v.Reason = "条目没有分享链接"
		default:
			if _, err := cellgw.SingBoxConfigJSON(link, "127.0.0.1:1080"); err != nil {
				v.Reason = cellgwLinkErrorCN(err)
			} else {
				v.Usable = true
			}
		}
		out = append(out, v)
	}
	jsonOK(w, map[string]any{"entries": out})
}
