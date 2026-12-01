package db

import (
	"database/sql"
	"fmt"
	"log"
)

// HopMapEntry is the frozen identity of one hop. Later edits of the live
// rule do not change a row that was already written: in-flight samples keep
// the user, line, exit, and one-way flag from the moment the hop was minted.
type HopMapEntry struct {
	NodeID    int64
	HopKey    string
	Proto     string
	Port      int
	HopID     int64
	RuleID    int64
	UserID    int64
	ViaNodeID int64
	ExitHost  string
	ExitPort  int
	IsLast    bool
	Position  int
	OneWay    bool
	// SegFirst is true when this hop is the first hop of its logical line.
	// Line quota adds this hop's own uplink and downlink, and attributes
	// them to ViaNodeID.
	SegFirst bool
}

// InsertHopMap records a new hop identity. An empty key is not an identity
// and is skipped. An existing key is left untouched so a retried insert
// cannot rewrite the frozen columns.
func InsertHopMap(tx DBTX, e HopMapEntry) error {
	if e.HopKey == "" {
		return nil
	}
	isLast, oneWay, segFirst := 0, 0, 0
	if e.IsLast {
		isLast = 1
	}
	if e.OneWay {
		oneWay = 1
	}
	if e.SegFirst {
		segFirst = 1
	}
	_, err := tx.Exec(`INSERT INTO hop_map(node_id, hop_key, proto, port, hop_id, rule_id, user_id, via_node_id, exit_host, exit_port, is_last, position, one_way, seg_first)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(node_id, hop_key) DO NOTHING`,
		e.NodeID, e.HopKey, e.Proto, e.Port, e.HopID, e.RuleID, e.UserID, e.ViaNodeID, e.ExitHost, e.ExitPort, isLast, e.Position, oneWay, segFirst)
	return err
}

// LookupHopMaps loads frozen identities for the given keys on one node.
func LookupHopMaps(d DBTX, nodeID int64, hopKeys []string) (map[string]*HopMapEntry, error) {
	out := map[string]*HopMapEntry{}
	if len(hopKeys) == 0 {
		return out, nil
	}
	q := `SELECT hop_key, proto, port, hop_id, rule_id, user_id, via_node_id, exit_host, exit_port, is_last, position, one_way, seg_first
		FROM hop_map WHERE node_id=? AND hop_key IN (`
	args := make([]any, 0, len(hopKeys)+1)
	args = append(args, nodeID)
	for i, k := range hopKeys {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, k)
	}
	q += `)`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		e := &HopMapEntry{NodeID: nodeID}
		var isLast, oneWay, segFirst int
		if err := rows.Scan(&e.HopKey, &e.Proto, &e.Port, &e.HopID, &e.RuleID, &e.UserID, &e.ViaNodeID, &e.ExitHost, &e.ExitPort, &isLast, &e.Position, &oneWay, &segFirst); err != nil {
			return nil, err
		}
		e.IsLast = isLast == 1
		e.OneWay = oneWay == 1
		e.SegFirst = segFirst == 1
		out[e.HopKey] = e
	}
	return out, rows.Err()
}

// LookupHopMapByPort is the temporary fallback for a legacy delta frame that
// has no hop_key. It returns the newest frozen row for that port. Callers
// must count every hit separately from hop_key matches.
func LookupHopMapByPort(d DBTX, nodeID int64, proto string, port int) (*HopMapEntry, error) {
	e := &HopMapEntry{NodeID: nodeID}
	var isLast, oneWay, segFirst int
	err := d.QueryRow(`SELECT hop_key, proto, port, hop_id, rule_id, user_id, via_node_id, exit_host, exit_port, is_last, position, one_way, seg_first
		FROM hop_map WHERE node_id=? AND proto=? AND port=? ORDER BY rowid DESC LIMIT 1`, nodeID, proto, port).
		Scan(&e.HopKey, &e.Proto, &e.Port, &e.HopID, &e.RuleID, &e.UserID, &e.ViaNodeID, &e.ExitHost, &e.ExitPort, &isLast, &e.Position, &oneWay, &segFirst)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.IsLast = isLast == 1
	e.OneWay = oneWay == 1
	e.SegFirst = segFirst == 1
	return e, nil
}

// CountUnmappedHopKeys is how many live hop keys have no frozen row.
func CountUnmappedHopKeys(d DBTX) (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM rule_hops rh
		WHERE rh.hop_key <> ''
		  AND NOT EXISTS (
		    SELECT 1 FROM hop_map hm
		    WHERE hm.node_id = rh.node_id AND hm.hop_key = rh.hop_key
		  )`).Scan(&n)
	return n, err
}

// WarnUnmappedHopKeys logs when a live hop key has no frozen row. Those
// counters cannot be billed until the rule is rebuilt or the backfill runs.
func WarnUnmappedHopKeys(d *sql.DB) {
	n, err := CountUnmappedHopKeys(d)
	if err != nil {
		log.Printf("hop_map: check unmapped hops: %v", err)
		return
	}
	if n > 0 {
		log.Printf("hop_map: %d rule hop(s) have no frozen row; those counters will not be billed until the rule is rebuilt", n)
	}
}

// CountHopMap returns how many frozen rows a rule still has. Used to prove
// that editing a rule does not delete the previous keys.
func CountHopMap(d DBTX, ruleID int64) (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM hop_map WHERE rule_id=?`, ruleID).Scan(&n)
	return n, err
}

// writeHopMapsForRule inserts one frozen row per hop of a rule that was just
// rebuilt. Old keys stay. Empty keys are skipped.
func writeHopMapsForRule(tx DBTX, ruleID int64) error {
	var ownerID sql.NullInt64
	var exitHost string
	var exitPort int
	var oneWay int
	err := tx.QueryRow(`SELECT r.owner_id, r.exit_host, r.exit_port, COALESCE(u.unidirectional, 0)
		FROM rules r LEFT JOIN users u ON u.id = r.owner_id WHERE r.id=?`, ruleID).
		Scan(&ownerID, &exitHost, &exitPort, &oneWay)
	if err != nil {
		return fmt.Errorf("hop_map rule %d: %w", ruleID, err)
	}
	var maxPos int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(position), 0) FROM rule_hops WHERE rule_id=?`, ruleID).Scan(&maxPos); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id, position, node_id, proto, listen_port, via_node_id, hop_key,
		position = (
			SELECT MIN(h2.position) FROM rule_hops h2
			WHERE h2.rule_id = rule_hops.rule_id AND h2.via_node_id = rule_hops.via_node_id
		)
		FROM rule_hops WHERE rule_id=? ORDER BY position`, ruleID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var entries []HopMapEntry
	for rows.Next() {
		var e HopMapEntry
		var segFirst int
		if err := rows.Scan(&e.HopID, &e.Position, &e.NodeID, &e.Proto, &e.Port, &e.ViaNodeID, &e.HopKey, &segFirst); err != nil {
			return err
		}
		e.SegFirst = segFirst == 1
		e.RuleID = ruleID
		if ownerID.Valid {
			e.UserID = ownerID.Int64
		}
		e.ExitHost = exitHost
		e.ExitPort = exitPort
		e.IsLast = e.Position == maxPos
		e.OneWay = oneWay == 1
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, e := range entries {
		if err := InsertHopMap(tx, e); err != nil {
			return err
		}
	}
	return nil
}
