package server

import (
	"net/http"
	"strings"

	"nft/internal/db"
)

// apiNodeCounterSnapshot pulls the connected agent's kernel totals and
// compares them with counter_cursor. The cursor is not updated.
func (s *Server) apiNodeCounterSnapshot(w http.ResponseWriter, r *http.Request) {
	id, err := urlParamInt64(r, "id")
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	n, err := db.GetNode(s.DB, id)
	if err != nil || n == nil {
		jsonErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if s.Hub == nil || !s.Hub.IsOnline(id) {
		jsonErr(w, http.StatusConflict, "节点未连接")
		return
	}
	snap, err := s.Hub.PullCounterSnapshot(id)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "未连接") {
			jsonErr(w, http.StatusConflict, "节点未连接")
			return
		}
		jsonErr(w, http.StatusBadGateway, msg)
		return
	}
	cursors, err := db.ListCounterCursors(s.DB, id)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	kernel := make([]db.KernelCounter, 0, len(snap.Samples))
	for _, sample := range snap.Samples {
		if sample.HopKey == "" {
			continue
		}
		var up, down int64
		if sample.CumUp != nil {
			up = *sample.CumUp
		}
		if sample.CumDown != nil {
			down = *sample.CumDown
		}
		kernel = append(kernel, db.KernelCounter{HopKey: sample.HopKey, CumUp: up, CumDown: down})
	}
	jsonOK(w, map[string]any{
		"node_id":  id,
		"hop_keys": snap.HopKeys,
		"rows":     db.ReconcileAgainstCursor(cursors, kernel),
	})
}
