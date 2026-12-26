package db

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// --- Cellular gateway (cellgw) storage ---------------------------------
//
// Configuration is stored in settings, one JSON document per node, with
// the profile set inside it (design §7: everything is modelled by
// profile; phase 1 only ever writes the "default" profile). Runtime
// status and counters live in cellgw_status (migration 0086) and are
// display-only — they never enter the traffic ledger.

func cellgwConfigKey(nodeID int64) string  { return fmt.Sprintf("cellgw.config.%d", nodeID) }
func cellgwEnabledKey(nodeID int64) string { return fmt.Sprintf("cellgw.enabled.%d", nodeID) }

// cellgwStoredDoc is the single settings value for a node's gateway:
// config + enabled in ONE document (audit C3). The pre-fix layout
// wrote the two as separate settings in separate statements, so a
// concurrent save (or a save racing a push) could hand the agent a
// torn pair — new config with old enabled, or vice versa. One key,
// one write, no tearing. The value stays encrypted via the secret
// settings path (it embeds exit links).
type cellgwStoredDoc struct {
	Enabled bool   `json:"enabled"`
	Config  string `json:"config"`
}

// decodeCellgwStored parses the stored value, accepting the legacy
// plain-config shape (pre-C3 rows hold the bare config document).
// The wrapper is recognised by having BOTH of its keys — a bare
// NodeConfig document has neither a top-level "enabled" nor a
// top-level "config" member.
func decodeCellgwStored(raw string) (cellgwStoredDoc, bool) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return cellgwStoredDoc{}, false
	}
	if _, hasEnabled := probe["enabled"]; !hasEnabled {
		return cellgwStoredDoc{}, false
	}
	if _, hasConfig := probe["config"]; !hasConfig {
		return cellgwStoredDoc{}, false
	}
	var doc cellgwStoredDoc
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return cellgwStoredDoc{}, false
	}
	return doc, true
}

// GetCellgwConfig returns (enabled, rawConfigJSON). rawConfigJSON is ""
// when the node has never been configured.
func GetCellgwConfig(d *sql.DB, nodeID int64) (bool, string, error) {
	raw, err := GetSettingSecret(d, cellgwConfigKey(nodeID))
	if err != nil {
		return false, "", err
	}
	if raw != "" {
		if doc, ok := decodeCellgwStored(raw); ok {
			return doc.Enabled, doc.Config, nil
		}
		// Legacy row: the bare config document; enabled lives in the
		// old separate key.
		en, err := GetSetting(d, cellgwEnabledKey(nodeID))
		if err != nil {
			return false, "", err
		}
		return en == "1", raw, nil
	}
	return false, "", nil
}

// SetCellgwConfig stores the config document and the enabled flag as
// one atomic settings write (audit C3).
func SetCellgwConfig(d *sql.DB, nodeID int64, enabled bool, rawConfig string) error {
	doc, err := json.Marshal(cellgwStoredDoc{Enabled: enabled, Config: rawConfig})
	if err != nil {
		return err
	}
	return SetSettingSecret(d, cellgwConfigKey(nodeID), string(doc))
}

// CellgwStatusRow is one row of cellgw_status.
type CellgwStatusRow struct {
	NodeID    int64           `json:"node_id"`
	Running   bool            `json:"running"`
	Restarts  int             `json:"restarts"`
	LastError string          `json:"last_error,omitempty"`
	Status    json.RawMessage `json:"status,omitempty"`   // cellgw.Status verbatim
	Counters  json.RawMessage `json:"counters,omitempty"` // extracted counters object
	UpdatedAt int64           `json:"updated_at"`
}

// UpsertCellgwStatus stores one agent status report. The counters
// object is lifted out of the child's status JSON for cheap display.
func UpsertCellgwStatus(d *sql.DB, nodeID int64, running bool, restarts int, lastError string, statusJSON []byte) error {
	var counters json.RawMessage
	if len(statusJSON) > 0 {
		var probe struct {
			Counters json.RawMessage `json:"counters"`
		}
		if err := json.Unmarshal(statusJSON, &probe); err == nil && len(probe.Counters) > 0 {
			counters = probe.Counters
		}
	}
	_, err := d.Exec(`
		INSERT INTO cellgw_status (node_id, running, restarts, last_error, status_json, counters_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(node_id) DO UPDATE SET
			running = excluded.running,
			restarts = excluded.restarts,
			last_error = excluded.last_error,
			status_json = excluded.status_json,
			counters_json = excluded.counters_json,
			updated_at = excluded.updated_at`,
		nodeID, boolToInt(running), restarts, lastError, string(statusJSON), string(counters),
		time.Now().Unix())
	return err
}

// GetCellgwStatus returns the stored status row, or nil when the node
// has never reported.
func GetCellgwStatus(d *sql.DB, nodeID int64) (*CellgwStatusRow, error) {
	var row CellgwStatusRow
	var running int
	var statusStr, countersStr string
	err := d.QueryRow(`
		SELECT node_id, running, restarts, last_error, status_json, counters_json, updated_at
		FROM cellgw_status WHERE node_id = ?`, nodeID).
		Scan(&row.NodeID, &running, &row.Restarts, &row.LastError, &statusStr, &countersStr, &row.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.Running = running != 0
	if statusStr != "" {
		row.Status = json.RawMessage(statusStr)
	}
	if countersStr != "" {
		row.Counters = json.RawMessage(countersStr)
	}
	return &row, nil
}

// Profile download variants (migration 0087). The token records which
// .mobileconfig variant it was minted for; the two variants coexist —
// minting one never disturbs tokens of the other.
const (
	CellgwVariantCellular = "cellular" // OnDemandRules: cellular only
	CellgwVariantAll      = "all"      // cellular + Wi-Fi
)

// CreateCellgwDownload mints a random one-profile download token valid
// for ttl. The token is the URL path segment — unguessable, single
// profile, expiring (design §7: random path + login still required by
// the route's auth group). An empty variant means "cellular".
func CreateCellgwDownload(d *sql.DB, nodeID int64, profile, variant string, ttl time.Duration) (string, error) {
	if variant == "" {
		variant = CellgwVariantCellular
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b)
	now := time.Now()
	_, err := d.Exec(`
		INSERT INTO cellgw_downloads (token, node_id, profile, variant, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		token, nodeID, profile, variant, now.Add(ttl).Unix(), now.Unix())
	if err != nil {
		return "", err
	}
	return token, nil
}

// LookupCellgwDownload resolves a token to (nodeID, profile, variant).
// Expired or unknown tokens report ok=false.
func LookupCellgwDownload(d *sql.DB, token string) (nodeID int64, profile, variant string, ok bool, err error) {
	var expires int64
	err = d.QueryRow(`SELECT node_id, profile, variant, expires_at FROM cellgw_downloads WHERE token = ?`, token).
		Scan(&nodeID, &profile, &variant, &expires)
	if err == sql.ErrNoRows {
		return 0, "", "", false, nil
	}
	if err != nil {
		return 0, "", "", false, err
	}
	if time.Now().Unix() > expires {
		return 0, "", "", false, nil
	}
	return nodeID, profile, variant, true, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
