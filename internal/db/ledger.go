package db

import (
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// LedgerSample is one hop's billable delta for a single panel hour.
// Up and Down are raw. The caller has already diffed a cumulative report
// or accepted a legacy delta. HopKey may be empty only for the legacy
// port fallback; that path must set LegacyFallback.
type LedgerSample struct {
	HopKey         string
	Proto          string
	Port           int
	Up             int64
	Down           int64
	LegacyFallback bool
}

// LedgerResult counts how a batch was stored. Unattributed bytes are also
// written; they are not dropped. TouchedUserIDs are the accounts whose line,
// exit, or cycle quota moved in this commit. The caller uses them to enforce
// quota. Order is by user id. A batch that only anchors a cursor, or that
// lands entirely in traffic_unattributed, leaves the slice empty.
type LedgerResult struct {
	AcceptedUp       int64
	AcceptedDown     int64
	UnattributedUp   int64
	UnattributedDown int64
	LegacyFallback   int
	Discontinuities  int
	TouchedUserIDs   []int64
}

// AddTrafficLedger upserts one hourly billing row. billed is the value
// already computed by the caller.
func AddTrafficLedger(tx DBTX, hour string, userID, ruleID, up, down, billed int64) error {
	if up == 0 && down == 0 && billed == 0 {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO traffic(hour, user_id, rule_id, up, down, billed) VALUES(?,?,?,?,?,?)
		ON CONFLICT(hour, user_id, rule_id) DO UPDATE SET
			up = up + excluded.up,
			down = down + excluded.down,
			billed = billed + excluded.billed`,
		hour, userID, ruleID, up, down, billed)
	return err
}

// AddTrafficNodeLedger upserts one hourly physical row.
func AddTrafficNodeLedger(tx DBTX, hour string, nodeID, up, down int64) error {
	if up == 0 && down == 0 {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO traffic_node(hour, node_id, up, down) VALUES(?,?,?,?)
		ON CONFLICT(hour, node_id) DO UPDATE SET
			up = up + excluded.up,
			down = down + excluded.down`,
		hour, nodeID, up, down)
	return err
}

// AddUnattributed stores bytes that had no hop identity.
func AddUnattributed(tx DBTX, hour string, nodeID int64, reason string, up, down int64) error {
	if up == 0 && down == 0 {
		return nil
	}
	if reason == "" {
		reason = "unknown_key"
	}
	_, err := tx.Exec(`INSERT INTO traffic_unattributed(hour, node_id, reason, up, down) VALUES(?,?,?,?,?)
		ON CONFLICT(hour, node_id, reason) DO UPDATE SET
			up = up + excluded.up,
			down = down + excluded.down`,
		hour, nodeID, reason, up, down)
	return err
}

// ApplyLedger writes one node's samples in a single transaction.
// Cumulative samples must already be diffed by the caller only when Cum is
// false. When Cum is true, Up/Down are kernel totals and this function
// diffs them against counter_cursor and then advances the cursor.
//
// Account quota moves only for a last hop received at or after cycle_start.
// SampleTS is that receive time. When it is zero, HourTS is used so a caller
// that only has the hour bucket keeps the old comparison. One-way billing
// reads the user's current switch, not the flag frozen on hop_map. Line quota
// adds the segment-first hop's own uplink and downlink to via_node_id. Exit
// quota adds the last hop's uplink and downlink. A missing identity is stored
// as unattributed and does not abort the rest of the batch.
type ApplyLedgerInput struct {
	NodeID   int64
	Hour     string
	HourTS   int64
	SampleTS int64
	Samples  []LedgerSample
	// Cum is true when Samples[].Up/Down are kernel totals.
	Cum bool
}

func ApplyLedger(d *sql.DB, in ApplyLedgerInput) (LedgerResult, error) {
	var res LedgerResult
	if len(in.Samples) == 0 {
		return res, nil
	}
	tx, err := d.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	type folded struct {
		entry *HopMapEntry
		up    int64
		down  int64
		// cum holds the kernel total to store when this batch is cumulative.
		cumUp, cumDown int64
		hasCum         bool
		legacy         bool
		reason         string
	}
	byKey := map[string]*folded{}
	var order []string
	var unattr []folded

	keys := make([]string, 0, len(in.Samples))
	for _, s := range in.Samples {
		if s.HopKey != "" {
			keys = append(keys, s.HopKey)
		}
	}
	mapped, err := LookupHopMaps(tx, in.NodeID, keys)
	if err != nil {
		return res, err
	}

	for _, s := range in.Samples {
		up, down := s.Up, s.Down
		var entry *HopMapEntry
		reason := ""
		legacy := s.LegacyFallback
		if s.HopKey == "" {
			reason = "no_hop_key"
			if legacy {
				entry, err = LookupHopMapByPort(tx, in.NodeID, s.Proto, s.Port)
				if err != nil {
					return res, err
				}
				if entry != nil {
					reason = ""
				}
			}
		} else {
			entry = mapped[s.HopKey]
			if entry == nil {
				reason = "unknown_key"
			}
		}
		if reason != "" {
			// A cumulative sample keeps a cursor even when its identity cannot
			// be resolved yet. Without one, every batch counts the whole kernel
			// total again: the unattributed ledger grows without bound and the
			// live speed reads as total-per-second. The cursor is keyed only by
			// hop_key, so it stays valid if hop_map catches up later.
			if in.Cum && s.HopKey != "" {
				delta, derr := ApplyCursorSample(tx, in.NodeID, s.HopKey, s.Proto, s.Port, up, down)
				if derr != nil {
					// A failed cursor write must not fall back to the raw total.
					up, down = 0, 0
				} else {
					up, down = delta.Up, delta.Down
				}
			}
			unattr = append(unattr, folded{up: up, down: down, reason: reason})
			continue
		}
		k := entry.HopKey
		f := byKey[k]
		if f == nil {
			f = &folded{entry: entry}
			byKey[k] = f
			order = append(order, k)
		}
		if in.Cum {
			// Latest total wins inside one batch. The cursor diff happens once.
			f.cumUp = up
			f.cumDown = down
			f.hasCum = true
		} else {
			f.up += up
			f.down += down
		}
		if legacy {
			f.legacy = true
		}
	}

	type ruleAcc struct {
		up, down, billed int64
	}
	type userAcc struct {
		rules      map[int64]*ruleAcc
		carry      int64
		milli      int64
		loaded     bool
		cycleStart int64
		billed     int64
		oneWay     bool
	}
	users := map[int64]*userAcc{}
	nodeUp, nodeDown := int64(0), int64(0)
	lineAdds := map[[2]int64]int64{}
	exitAdds := map[string]struct {
		userID int64
		host   string
		port   int
		raw    int64
	}{}

	for _, k := range order {
		f := byKey[k]
		e := f.entry
		up, down := f.up, f.down
		if f.hasCum {
			delta, err := ApplyCursorSample(tx, in.NodeID, e.HopKey, e.Proto, e.Port, f.cumUp, f.cumDown)
			if err != nil {
				return res, err
			}
			if delta.Discontinuity {
				res.Discontinuities++
			}
			up, down = delta.Up, delta.Down
		}
		if up < 0 {
			up = 0
		}
		if down < 0 {
			down = 0
		}
		if up == 0 && down == 0 {
			continue
		}
		nodeUp += up
		nodeDown += down
		res.AcceptedUp += up
		res.AcceptedDown += down
		if f.legacy {
			res.LegacyFallback++
		}
		if e.SegFirst && e.ViaNodeID != 0 && e.UserID != 0 {
			lineAdds[[2]int64{e.UserID, e.ViaNodeID}] += up + down
		}
		if !e.IsLast || e.UserID == 0 {
			continue
		}
		acc := users[e.UserID]
		if acc == nil {
			acc = &userAcc{rules: map[int64]*ruleAcc{}}
			users[e.UserID] = acc
		}
		if !acc.loaded {
			var milli, carry, cycleStart int64
			var uni int
			err := tx.QueryRow(`SELECT billing_rate_milli, cycle_carry, cycle_start, unidirectional FROM users WHERE id=?`, e.UserID).
				Scan(&milli, &carry, &cycleStart, &uni)
			if err == sql.ErrNoRows {
				// The user row is gone. The hop still names them, so the
				// ledger keeps the bytes at the default rate and both directions.
				milli, carry, cycleStart = 1000, 0, 0
			} else if err != nil {
				return res, err
			}
			if milli <= 0 {
				milli = 1000
			}
			acc.milli = milli
			acc.carry = carry
			acc.cycleStart = cycleStart
			acc.oneWay = uni == 1
			acc.loaded = true
		}
		chargeable := up + down
		if acc.oneWay {
			chargeable = up
		}
		billed, next := ChargeBilled(chargeable, acc.milli, acc.carry)
		acc.carry = next
		acc.billed += billed
		ra := acc.rules[e.RuleID]
		if ra == nil {
			ra = &ruleAcc{}
			acc.rules[e.RuleID] = ra
		}
		ra.up += up
		ra.down += down
		ra.billed += billed
		ek := fmt.Sprintf("%d\x00%s\x00%d", e.UserID, e.ExitHost, e.ExitPort)
		ex := exitAdds[ek]
		ex.userID = e.UserID
		ex.host = e.ExitHost
		ex.port = e.ExitPort
		ex.raw += up + down
		exitAdds[ek] = ex
	}

	for _, u := range unattr {
		up, down := u.up, u.down
		if up < 0 {
			up = 0
		}
		if down < 0 {
			down = 0
		}
		if err := AddUnattributed(tx, in.Hour, in.NodeID, u.reason, up, down); err != nil {
			return res, err
		}
		res.UnattributedUp += up
		res.UnattributedDown += down
	}

	if err := AddTrafficNodeLedger(tx, in.Hour, in.NodeID, nodeUp, nodeDown); err != nil {
		return res, err
	}
	// Quota enforcement follows this commit, not the reporting port. A hop_key
	// can still bill after the live listen port has moved.
	touched := map[int64]struct{}{}
	for uid, acc := range users {
		for ruleID, ra := range acc.rules {
			if err := AddTrafficLedger(tx, in.Hour, uid, ruleID, ra.up, ra.down, ra.billed); err != nil {
				return res, err
			}
		}
		sampleTS := in.SampleTS
		if sampleTS <= 0 {
			sampleTS = in.HourTS
		}
		inCycle := sampleTS >= acc.cycleStart
		cycleBilled := int64(0)
		if inCycle {
			cycleBilled = acc.billed
		}
		if cycleBilled > 0 && uid != 0 {
			touched[uid] = struct{}{}
		}
		if _, err := tx.Exec(`UPDATE users SET
			cycle_billed = cycle_billed + ?,
			total_billed = total_billed + ?,
			cycle_carry = ?
			WHERE id=?`, cycleBilled, acc.billed, acc.carry, uid); err != nil {
			return res, err
		}
	}
	for key, raw := range lineAdds {
		if raw > 0 && key[0] != 0 {
			touched[key[0]] = struct{}{}
		}
		if _, err := tx.Exec(`UPDATE user_nodes SET cycle_raw = cycle_raw + ? WHERE user_id=? AND node_id=?`, raw, key[0], key[1]); err != nil {
			return res, err
		}
	}
	for _, ex := range exitAdds {
		// present=0 means the exit was removed from the subscription. Its
		// quota must not move, or a dead row would still fill up. The user is
		// still reported so a downlink-only one-way batch can enforce the exit.
		if ex.raw > 0 && ex.userID != 0 {
			touched[ex.userID] = struct{}{}
		}
		if _, err := tx.Exec(`UPDATE user_landing_exits SET cycle_raw = cycle_raw + ? WHERE user_id=? AND host=? AND port=? AND present=1`,
			ex.raw, ex.userID, ex.host, ex.port); err != nil {
			return res, err
		}
	}
	if len(touched) > 0 {
		res.TouchedUserIDs = make([]int64, 0, len(touched))
		for id := range touched {
			res.TouchedUserIDs = append(res.TouchedUserIDs, id)
		}
		sort.Slice(res.TouchedUserIDs, func(i, j int) bool {
			return res.TouchedUserIDs[i] < res.TouchedUserIDs[j]
		})
	}
	return res, tx.Commit()
}

// LedgerHour is the panel hour bucket for a receive time, fixed to Asia/Shanghai.
// ts is the unix start of that hour, which is what cycle_start is compared
// against. A batch received after the cycle moves still lands in its own
// hour, and an hour older than cycle_start does not move the cycle counter.
func LedgerHour(t time.Time) (key string, ts int64) {
	local := t.In(panelBusinessLocation)
	start := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), 0, 0, 0, panelBusinessLocation)
	return hourKey(t), start.Unix()
}
