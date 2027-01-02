package server

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"

	"nft/internal/db"
)

// Alert-state persistence (v0.26.8, batch A item 3). Segment degradation
// alert progress and auto-switch group bookkeeping (suppression reason,
// consecutive bad-cycle counters behind the fuse logic, alert latches)
// used to live only in autoswitchRuntime memory: a panel restart forgot
// an ongoing incident and could send its trigger alert a second time.
// They now mirror into the alert_state table — written only when a state
// actually changes, read back once when the runtime is created — so:
//   - an incident still ongoing across a restart does NOT re-fire its
//     trigger alert;
//   - a cooldown keeps counting from the persisted alert time;
//   - a recovery after a restart still sends its recovery alert (the
//     persisted "alerted" latch is what lets the scan notice the
//     bad→good transition).

type segAlertPersist struct {
	BadCycles int   `json:"bad_cycles"`
	Since     int64 `json:"since"`
	Alerted   bool  `json:"alerted"`
	AlertedAt int64 `json:"alerted_at"`
}

func segAlertStateKey(k segRef) string {
	return fmt.Sprintf("seg|%d|%d|%s", k.From, k.To, k.Target)
}

func parseSegAlertKey(key string) (segRef, bool) {
	parts := strings.SplitN(key, "|", 4)
	if len(parts) != 4 || parts[0] != "seg" {
		return segRef{}, false
	}
	from, err1 := strconv.ParseInt(parts[1], 10, 64)
	to, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil {
		return segRef{}, false
	}
	return segRef{From: from, To: to, Target: parts[3]}, true
}

func (s *Server) persistSegAlert(k segRef, st *segAlertState) {
	if st == nil || (st.badCycles == 0 && !st.alerted && st.since == 0) {
		if err := db.DeleteAlertState(s.DB, segAlertStateKey(k)); err != nil {
			log.Printf("autoswitch: clear seg alert state %v: %v", k, err)
		}
		return
	}
	b, _ := json.Marshal(segAlertPersist{BadCycles: st.badCycles, Since: st.since, Alerted: st.alerted, AlertedAt: st.alertedAt})
	if err := db.SetAlertState(s.DB, segAlertStateKey(k), string(b)); err != nil {
		log.Printf("autoswitch: persist seg alert state %v: %v", k, err)
	}
}

func (s *Server) loadSegAlertStates(rt *autoswitchRuntime) {
	states, err := db.ListAlertStates(s.DB, "seg|")
	if err != nil {
		log.Printf("autoswitch: load seg alert states: %v", err)
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for key, raw := range states {
		ref, ok := parseSegAlertKey(key)
		if !ok {
			continue
		}
		var p segAlertPersist
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			continue
		}
		rt.segAlerts[ref] = &segAlertState{badCycles: p.BadCycles, since: p.Since, alerted: p.Alerted, alertedAt: p.AlertedAt}
	}
}

type groupStatePersist struct {
	HardCycles    int    `json:"hard_cycles"`
	CongestCycles int    `json:"congest_cycles"`
	LastSwitchAt  int64  `json:"last_switch_at"`
	LastReason    string `json:"last_reason"`
	Suppress      string `json:"suppress"`
	SuppressAt    int64  `json:"suppress_at"`
	ExitDown      bool   `json:"exit_down"`
}

func groupStateKey(id int64) string { return fmt.Sprintf("group|%d", id) }

func (s *Server) persistGroupState(id int64, st *aswGroupState) {
	if st == nil {
		return
	}
	b, _ := json.Marshal(groupStatePersist{
		HardCycles: st.hardCycles, CongestCycles: st.congestCycles,
		LastSwitchAt: st.lastSwitchAt, LastReason: st.lastReason,
		Suppress: st.suppress, SuppressAt: st.suppressAt, ExitDown: st.exitDown,
	})
	if err := db.SetAlertState(s.DB, groupStateKey(id), string(b)); err != nil {
		log.Printf("autoswitch: persist group state %d: %v", id, err)
	}
}

// loadPersistedRuntimeStates restores group states and fused latches into
// a freshly created runtime. Segment alert states load lazily on the
// first segAlertScan (loadSegAlertStates).
func (s *Server) loadPersistedRuntimeStates(rt *autoswitchRuntime) {
	states, err := db.ListAlertStates(s.DB, "group|")
	if err != nil {
		log.Printf("autoswitch: load group states: %v", err)
	} else {
		for key, raw := range states {
			id, err := strconv.ParseInt(strings.TrimPrefix(key, "group|"), 10, 64)
			if err != nil {
				continue
			}
			var p groupStatePersist
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				continue
			}
			rt.groups[id] = &aswGroupState{
				hardCycles: p.HardCycles, congestCycles: p.CongestCycles,
				lastSwitchAt: p.LastSwitchAt, lastReason: p.LastReason,
				seeded: true, exitDown: p.ExitDown,
				suppress: p.Suppress, suppressAt: p.SuppressAt,
			}
		}
	}
	latches, err := db.ListAlertStates(s.DB, "latch|")
	if err != nil {
		log.Printf("autoswitch: load alert latches: %v", err)
		return
	}
	for key := range latches {
		rt.alerted[strings.TrimPrefix(key, "latch|")] = true
	}
}
