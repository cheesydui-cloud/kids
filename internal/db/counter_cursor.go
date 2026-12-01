package db

import (
	"database/sql"
	"fmt"
)

// CounterCursor is the last kernel total accepted for one hop.
type CounterCursor struct {
	NodeID  int64
	HopKey  string
	Proto   string
	Port    int
	CumUp   int64
	CumDown int64
}

// CursorDelta is the bytes to bill from one cumulative sample, plus whether
// the kernel total moved backwards (a flush). Backwards is not an error:
// the new total is itself the delta, because the previous total was lost
// when the table was recreated.
type CursorDelta struct {
	Up, Down      int64
	Discontinuity bool
	HadCursor     bool
}

// DiffCursor computes the billable delta. A missing cursor anchors the
// reported total and bills nothing: charging it would dump the kernel's
// whole life into the quota on the first sample after an upgrade or a new
// hop key. The next sample bills the difference. A total below an existing
// cursor is a kernel reset and contributes the new total, not a negative number.
func DiffCursor(prev *CounterCursor, cumUp, cumDown int64) CursorDelta {
	if prev == nil {
		return CursorDelta{}
	}
	d := CursorDelta{HadCursor: true}
	if cumUp >= prev.CumUp {
		d.Up = cumUp - prev.CumUp
	} else {
		d.Up = cumUp
		d.Discontinuity = true
	}
	if cumDown >= prev.CumDown {
		d.Down = cumDown - prev.CumDown
	} else {
		d.Down = cumDown
		d.Discontinuity = true
	}
	return d
}

// LoadCounterCursors returns the stored totals for the given hop keys on one node.
func LoadCounterCursors(d DBTX, nodeID int64, hopKeys []string) (map[string]*CounterCursor, error) {
	out := map[string]*CounterCursor{}
	if len(hopKeys) == 0 {
		return out, nil
	}
	q := `SELECT hop_key, proto, port, cum_up, cum_down FROM counter_cursor WHERE node_id=? AND hop_key IN (`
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
		c := &CounterCursor{NodeID: nodeID}
		if err := rows.Scan(&c.HopKey, &c.Proto, &c.Port, &c.CumUp, &c.CumDown); err != nil {
			return nil, err
		}
		out[c.HopKey] = c
	}
	return out, rows.Err()
}

// UpsertCounterCursor stores the latest accepted kernel total. The caller
// passes the reported cumulative value, not the delta.
func UpsertCounterCursor(d DBTX, c CounterCursor) error {
	if c.HopKey == "" {
		return fmt.Errorf("empty hop_key is not a cursor identity")
	}
	_, err := d.Exec(`INSERT INTO counter_cursor(node_id, hop_key, proto, port, cum_up, cum_down)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(node_id, hop_key) DO UPDATE SET
			proto=excluded.proto, port=excluded.port, cum_up=excluded.cum_up, cum_down=excluded.cum_down`,
		c.NodeID, c.HopKey, c.Proto, c.Port, c.CumUp, c.CumDown)
	return err
}

// PeekCursorSample diffs one cumulative report without advancing the cursor.
// The writer advances the cursor in the same transaction as the ledger.
func PeekCursorSample(d DBTX, nodeID int64, hopKey string, cumUp, cumDown int64) (CursorDelta, error) {
	if hopKey == "" {
		return CursorDelta{}, fmt.Errorf("empty hop_key is not a cursor identity")
	}
	row := d.QueryRow(`SELECT proto, port, cum_up, cum_down FROM counter_cursor WHERE node_id=? AND hop_key=?`, nodeID, hopKey)
	c := CounterCursor{NodeID: nodeID, HopKey: hopKey}
	switch err := row.Scan(&c.Proto, &c.Port, &c.CumUp, &c.CumDown); err {
	case nil:
		return DiffCursor(&c, cumUp, cumDown), nil
	case sql.ErrNoRows:
		return DiffCursor(nil, cumUp, cumDown), nil
	default:
		return CursorDelta{}, err
	}
}

// ApplyCursorSample diffs one cumulative report against the stored cursor and
// advances the cursor to the reported total. The returned delta is what the
// caller should bill. A second call with the same totals returns zeros.
func ApplyCursorSample(d DBTX, nodeID int64, hopKey, proto string, port int, cumUp, cumDown int64) (CursorDelta, error) {
	if hopKey == "" {
		return CursorDelta{}, fmt.Errorf("empty hop_key is not a cursor identity")
	}
	var prev *CounterCursor
	row := d.QueryRow(`SELECT proto, port, cum_up, cum_down FROM counter_cursor WHERE node_id=? AND hop_key=?`, nodeID, hopKey)
	c := CounterCursor{NodeID: nodeID, HopKey: hopKey}
	switch err := row.Scan(&c.Proto, &c.Port, &c.CumUp, &c.CumDown); err {
	case nil:
		prev = &c
	case sql.ErrNoRows:
	default:
		return CursorDelta{}, err
	}
	delta := DiffCursor(prev, cumUp, cumDown)
	if err := UpsertCounterCursor(d, CounterCursor{
		NodeID: nodeID, HopKey: hopKey, Proto: proto, Port: port, CumUp: cumUp, CumDown: cumDown,
	}); err != nil {
		return CursorDelta{}, err
	}
	return delta, nil
}
