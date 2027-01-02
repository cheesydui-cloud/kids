package db

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"time"
)

const (
	NodeRoleEntry int64 = 1 << 0
	NodeRoleVia   int64 = 1 << 1
)

type User struct {
	ID                    int64          `json:"id"`
	Username              string         `json:"username"`
	PwHash                string         `json:"-"`
	Role                  string         `json:"role"`
	Disabled              bool           `json:"disabled"`
	DisableReason         sql.NullString `json:"disable_reason"`
	MaxForwards           int            `json:"max_forwards"`
	TrafficQuotaBytes     int64          `json:"traffic_quota_bytes"`
	TrafficUsedBytes      int64          `json:"traffic_used_bytes"`
	TotalTrafficUsedBytes int64          `json:"total_traffic_used_bytes"`
	// TrafficResetDays is the rolling window length in days; 0 means never auto-reset
	// unless TrafficResetDay is set. TrafficResetDay 1-28 is that calendar day
	// at 00:00 Asia/Shanghai. 29-31 means the last day of the month. 0 keeps
	// the rolling window.
	TrafficResetDays   int           `json:"traffic_reset_days"`
	TrafficResetDay    int           `json:"traffic_reset_day"`
	LastTrafficResetAt int64         `json:"last_traffic_reset_at"`
	CreatedAt          int64         `json:"created_at"`
	ExpiresAt          sql.NullInt64 `json:"expires_at"`
	SpeedLimitMBytes   int           `json:"speed_limit_mbytes"`
	// LandingSubURL is an optional subscription URL; LandingURIs is an optional
	// newline-separated list of proxy URIs. They combine into the user's set of
	// landing nodes (see internal/landing). Both empty means no landing source.
	LandingSubURL string  `json:"landing_sub_url"`
	LandingURIs   string  `json:"landing_uris"`
	AdminNote     string  `json:"admin_note"`
	BillingRate   float64 `json:"billing_rate"`
	// Unidirectional bills the account quota on uplink only. The switch is read
	// on each batch, so a change applies to the next sample without a rebuild.
	Unidirectional bool `json:"unidirectional"`
	// Directional ledgers are raw last-hop bytes, independent of billing_rate.
	// Cycle columns follow the quota window. Lifetime columns survive that
	// reset and drop only on an admin reset. They start at 0 after upgrade.
	TrafficUpBytes        int64 `json:"traffic_up_bytes"`
	TrafficDownBytes      int64 `json:"traffic_down_bytes"`
	TotalTrafficUpBytes   int64 `json:"total_traffic_up_bytes"`
	TotalTrafficDownBytes int64 `json:"total_traffic_down_bytes"`
	// BillingRateMilli is BillingRate in thousandths. CycleBilled is the
	// quota counter for the window that started at CycleStart. CycleCarry
	// holds the unused remainder so rounding is exact across batches.
	// TotalBilled survives a cycle reset.
	BillingRateMilli int64 `json:"billing_rate_milli"`
	CycleStart       int64 `json:"cycle_start"`
	CycleCarry       int64 `json:"cycle_carry"`
	CycleBilled      int64 `json:"cycle_billed"`
	TotalBilled      int64 `json:"total_billed"`
	// GroupID is the folder the user sits in (0 = ungrouped). GroupName is a
	// denormalized label kept in sync for display and legacy clients.
	GroupID   int64  `json:"group_id"`
	GroupName string `json:"group_name"`
	// SortOrder is the admin list display order (drag-and-drop).
	SortOrder int64 `json:"sort_order"`
	// RuleCount is not a users-table column; it is filled by FillUserRuleCounts
	// so the user list can show used/total rule quota.
	RuleCount int `json:"rule_count"`
	// OpenRequests lists kinds with an open user_requests row (renew, quota).
	// Filled by FillOpenUserRequests; empty when the user has nothing pending.
	OpenRequests []string `json:"open_requests,omitempty"`
}

type Node struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	NodeType string `json:"node_type"`
	OwnerID  *int64 `json:"owner_id,omitempty"`
	Address  string `json:"address"`
	// Secret is the node's WS auth credential — the only thing an agent presents
	// to connect. It must never be serialized to user-facing responses (a granted
	// user could otherwise impersonate the node). json:"-" makes leaking it opt-in:
	// the admin node-detail endpoint re-adds it explicitly via nodeWithSecret.
	Secret              string         `json:"-"`
	RelayHost           string         `json:"relay_host"`
	RelayHostV6         string         `json:"relay_host_v6"`
	RelayHostDeclared   bool           `json:"relay_host_declared"`
	RelayHostV6Declared bool           `json:"relay_host_v6_declared"`
	Online              int            `json:"online"`
	AgentVersion        string         `json:"agent_version"`
	AgentSHA            string         `json:"agent_sha"`
	LastSeen            *int64         `json:"last_seen,omitempty"`
	LastApplyAt         sql.NullInt64  `json:"last_apply_at"`
	LastError           sql.NullString `json:"last_error"`
	LastWarning         string         `json:"last_warning"`
	Disabled            bool           `json:"disabled"`
	LocalMigratedAt     *int64         `json:"local_migrated_at,omitempty"`
	PortRange           string         `json:"port_range"`
	SortOrder           int64          `json:"sort_order"`
	CreatedAt           int64          `json:"created_at"`
	LastUpgradeAt       sql.NullInt64  `json:"last_upgrade_at"`
	LastUpgradeVersion  string         `json:"last_upgrade_version,omitempty"`
	LastUpgradeStatus   string         `json:"last_upgrade_status,omitempty"`
	LastUpgradeError    string         `json:"last_upgrade_error,omitempty"`
	RateMultiplier      float64        `json:"rate_multiplier"`
	Unidirectional      bool           `json:"unidirectional"`
	// NoDirectExit forbids the node from terminating a rule chain: it cannot
	// launch the exit segment, so a rule entering here must cascade into at
	// least one more middle layer.
	NoDirectExit bool `json:"no_direct_exit"`
	// Roles is a bitmask of what the node can be used as: NodeRoleEntry means
	// it can be picked as a rule's entry, NodeRoleVia means it can be attached
	// behind an upstream node as a middle-layer segment. A node may hold both.
	Roles int64 `json:"roles"`

	// Admin-only operations metadata (folder / remark / renewal date / cost).
	// json:"-" keeps it out of tenant-facing responses; the admin node list and
	// detail endpoints re-add it through server.adminNodeView.
	GroupID          int64  `json:"-"`
	GroupName        string `json:"-"`
	Remark           string `json:"-"`
	ExpiresAt        int64  `json:"-"`
	MonthlyCostCents int64  `json:"-"`
	// Agent-reported notes. json:"-" keeps them out of tenant JSON; admin
	// list/detail re-add them through server.adminNodeView. Old agents leave
	// these empty.
	LastDisconnectReason string `json:"-"`
	LastDisconnectAt     int64  `json:"-"`
	EgressNote           string `json:"-"`
	ResourceWarning      string `json:"-"`
	// EntryRelayHost/EntryRelayHostV6/ExitRelayHostV6 are not real columns —
	// ResolveCompositeRelayStack fills them in-memory for composite nodes only
	// (entry = first hop's own relay fields, exit = last hop's v6 relay field).
	// RateMultiplier above needs no such resolution: it is a real column on
	// every node, composite included. Single/self nodes leave the relay-stack
	// fields empty; callers fall back to the node's own RelayHost/RelayHostV6
	// in that case.
	EntryRelayHost   string `json:"entry_relay_host,omitempty"`
	EntryRelayHostV6 string `json:"entry_relay_host_v6,omitempty"`
	ExitRelayHostV6  string `json:"exit_relay_host_v6,omitempty"`
	// Hops is not a real column — for a composite node it holds the ordered
	// member hops (physical child nodes) with their names, filled in-memory by
	// ResolveCompositeHops so the UI can flatten the composite into its member
	// chain for display and preview. Empty for single nodes.
	Hops []NodeChildHop `json:"hops,omitempty"`
	// Optional Cloudflare DNS sync for the entry relay domain. When CFSync
	// is on, RelayHost should be a stable domain; BackendIP is the A-record
	// value pushed to Cloudflare. Users never need these fields — they keep
	// connecting to the domain while the operator swaps BackendIP.
	BackendIP    string `json:"backend_ip"`
	CFSync       bool   `json:"cf_sync"`
	CFZoneID     string `json:"cf_zone_id"`
	CFRecordName string `json:"cf_record_name"`
	CFLastSyncAt int64  `json:"cf_last_sync_at"`
	CFLastError  string `json:"cf_last_error"`
	CFLastIP     string `json:"cf_last_ip"`
	// Dual-IP nodes (IX boxes whose entry and exit are different IPs in
	// different countries): EgressIP is the admin's manual override of the
	// node's outbound identity; EgressIPProbed is the agent's latest
	// self-probed outbound IPv4, refreshed on every hello, with
	// EgressIPProbedAt its unix time. The effective egress — what the next
	// hop and any whitelist see as this node — is override, else a PUBLIC
	// probed value, else the panel-observed connection source (below),
	// else the entry address. Empty everywhere means "same as entry". A
	// non-public probed value (a NAT box's LAN address) never counts.
	EgressIP         string `json:"egress_ip"`
	EgressIPProbed   string `json:"egress_ip_probed"`
	EgressIPProbedAt int64  `json:"egress_ip_probed_at"`
	// EgressIPObserved is the source address of the agent's control
	// connection as seen by the panel (v0.26.7), with its unix time. On a
	// NAT box the self-probe returns the private LAN address while this
	// observed address is the public NAT identity; only public IPv4
	// values are stored. Readers additionally filter non-public probed
	// values, so private rows written by v0.26.6 self-heal.
	EgressIPObserved   string `json:"egress_ip_observed"`
	EgressIPObservedAt int64  `json:"egress_ip_observed_at"`
	// Monthly traffic pack (v0.26.8): TrafficPackBytes is the operator
	// package size in bytes (0 = pack tracking off, the default for every
	// pre-existing node); TrafficResetDay is the pack cycle's reset day of
	// month (1-31, values past month end clamp to the last day; 0 = the
	// calendar month). Admin-only like the other ops metadata: json:"-"
	// keeps it out of tenant responses; the admin views re-add it.
	TrafficPackBytes int64 `json:"-"`
	TrafficResetDay  int   `json:"-"`
}

// NodeChildHop is one member of a composite node's chain, resolved to its
// physical child node's name and type for display. Mode is the segment mode the
// composite stored for that hop.
type NodeChildHop struct {
	NodeID   int64  `json:"node_id"`
	Name     string `json:"name"`
	NodeType string `json:"node_type"`
	Mode     string `json:"mode"`
	Online   int    `json:"online"`
	Disabled bool   `json:"disabled"`
}

type Rule struct {
	ID              int64         `json:"id"`
	NodeID          int64         `json:"node_id"`
	OwnerID         sql.NullInt64 `json:"owner_id"`
	Name            string        `json:"name"`
	Proto           string        `json:"proto"`
	ExitHost        string        `json:"exit_host"`
	ExitPort        int           `json:"exit_port"`
	EntryListenPort int           `json:"entry_listen_port"`
	Comment         string        `json:"comment"`
	Disabled        bool          `json:"disabled"`
	CreatedAt       int64         `json:"created_at"`
	// EntryFamily selects which of the entry node's relay addresses the entry
	// endpoint advertises: "v4" (default), "v6", or "both". Validated and
	// resolved against the entry node's relay_host/relay_host_v6 in RegenerateRule.
	EntryFamily string `json:"entry_family"`
	// ViaNodeIDs is the ordered middle-layer path the rule's chain runs
	// through (entry excluded). Persisted so node_id edits re-derive the same
	// chain; empty for plain single/composite rules.
	ViaNodeIDs []int64 `json:"via_node_ids"`
	// TotalBytes is not a rules-table column; it is filled by FillRuleTraffic
	// from the entry hop so list/detail responses can show per-rule traffic.
	TotalBytes int64 `json:"total_bytes"`
	// BilledBytes is the rate-neutral billed base (raw × entry_node_mult).
	// The UI multiplies it by the user's billing_rate to show consumed traffic.
	BilledBytes int64 `json:"billed_bytes"`
	// ExitBytes is the raw upload+download traffic observed at the rule's final
	// hop (the landing exit). User billing is based on this value, not on the
	// entry hop or any intermediate multiplier.
	ExitBytes int64 `json:"exit_bytes"`
	// Directional totals come from the last-hop ledger. Cycle columns count
	// hours at or after the owner's cycle_start hour. They are display fields.
	UpBytes        int64 `json:"up_bytes"`
	DownBytes      int64 `json:"down_bytes"`
	CycleUpBytes   int64 `json:"cycle_up_bytes"`
	CycleDownBytes int64 `json:"cycle_down_bytes"`
}

type RuleHop struct {
	ID         int64  `json:"id"`
	RuleID     int64  `json:"rule_id"`
	Position   int    `json:"position"`
	NodeID     int64  `json:"node_id"`
	Proto      string `json:"proto"`
	ListenPort int    `json:"listen_port"`
	TargetHost string `json:"target_host"`
	TargetPort int    `json:"target_port"`
	Mode       string `json:"mode"`
	// ViaNodeID is the logical-segment node this physical hop was expanded
	// from (entry segment = the rule's node_id; explicit-hops path = the
	// hop's own node). Quota suppression, per-grant accounting and shaping
	// group hops by it rather than by physical node.
	ViaNodeID     int64  `json:"via_node_id"`
	Comment       string `json:"comment"`
	LastBytes     int64  `json:"last_bytes"`
	LastBytesUp   int64  `json:"last_bytes_up"`
	LastBytesDown int64  `json:"last_bytes_down"`
	TotalBytes    int64  `json:"total_bytes"`
	BilledBytes   int64  `json:"billed_bytes"`
	// HopKey is this hop's identity. It is random so a rebuilt hop on the same
	// port cannot be mistaken for the hop it replaced. Empty means a fixture
	// or an old writer omitted it; empty is not an identity.
	HopKey string `json:"hop_key"`
}

func RandToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// NewHopKey is the identity minted when a hop row is created. Eight random
// bytes encode to 16 hex characters, matching the migration backfill.
func NewHopKey() string {
	return RandToken(8)
}

// HashToken derives the at-rest form of a bearer credential (session cookie or
// API token). These tokens are already high-entropy random values, so a plain
// SHA-256 is sufficient — no salt/bcrypt needed — and lets lookups stay a single
// indexed equality match on the hash. Only the hash is ever stored, so a DB
// leak no longer exposes replayable credentials.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// tokenPrefix returns the first 8 chars of a token for display, or the whole
// token if shorter. It lets the UI show a recognizable prefix without keeping
// the full plaintext at rest.
func tokenPrefix(token string) string {
	if len(token) < 8 {
		return token
	}
	return token[:8]
}

func now() int64 { return time.Now().Unix() }

// Users

func CreateUser(d *sql.DB, username, pwHash, role string) (int64, error) {
	res, err := d.Exec(`INSERT INTO users(username, pw_hash, role, created_at, sort_order)
		VALUES (?,?,?,?, (SELECT COALESCE(MAX(sort_order),0)+1 FROM users))`,
		username, pwHash, role, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func scanUser(r rowScanner) (*User, error) {
	u := &User{}
	var disabled, unidirectional int
	if err := r.Scan(&u.ID, &u.Username, &u.PwHash, &u.Role, &disabled, &u.DisableReason, &u.MaxForwards, &u.TrafficQuotaBytes, &u.TrafficResetDays, &u.LastTrafficResetAt, &u.CreatedAt, &u.ExpiresAt, &u.SpeedLimitMBytes, &u.LandingSubURL, &u.LandingURIs, &u.AdminNote, &u.GroupName, &u.GroupID, &u.SortOrder, &unidirectional, &u.BillingRateMilli, &u.CycleStart, &u.CycleCarry, &u.CycleBilled, &u.TotalBilled, &u.TrafficResetDay); err != nil {
		return nil, err
	}
	finishUser(u, disabled, unidirectional)
	return u, nil
}

func scanUserPublic(r rowScanner) (*User, error) {
	u := &User{}
	var disabled, unidirectional int
	if err := r.Scan(&u.ID, &u.Username, &u.Role, &disabled, &u.DisableReason, &u.MaxForwards, &u.TrafficQuotaBytes, &u.TrafficResetDays, &u.LastTrafficResetAt, &u.CreatedAt, &u.ExpiresAt, &u.SpeedLimitMBytes, &u.LandingSubURL, &u.LandingURIs, &u.AdminNote, &u.GroupName, &u.GroupID, &u.SortOrder, &unidirectional, &u.BillingRateMilli, &u.CycleStart, &u.CycleCarry, &u.CycleBilled, &u.TotalBilled, &u.TrafficResetDay); err != nil {
		return nil, err
	}
	finishUser(u, disabled, unidirectional)
	return u, nil
}

// finishUser derives the display rate from the stored thousandths. Directional
// byte fields stay zero until attachTrafficDisplay fills them from the ledger.
func finishUser(u *User, disabled, unidirectional int) {
	u.Disabled = disabled == 1
	u.Unidirectional = unidirectional == 1
	if u.BillingRateMilli <= 0 {
		u.BillingRate = 1
	} else {
		u.BillingRate = float64(u.BillingRateMilli) / 1000
	}
	u.TrafficUsedBytes = u.CycleBilled
	u.TotalTrafficUsedBytes = u.TotalBilled
}

const userDirectionCols = `, unidirectional, billing_rate_milli, cycle_start, cycle_carry, cycle_billed, total_billed, traffic_reset_day`

const userCols = `id, username, pw_hash, role, disabled, disable_reason, max_forwards, traffic_quota_bytes, traffic_reset_days, last_traffic_reset_at, created_at, expires_at, speed_limit_mbytes, landing_sub_url, landing_uris, admin_note, group_name, group_id, sort_order` + userDirectionCols

const userPublicCols = `id, username, role, disabled, disable_reason, max_forwards, traffic_quota_bytes, traffic_reset_days, last_traffic_reset_at, created_at, expires_at, speed_limit_mbytes, landing_sub_url, landing_uris, admin_note, group_name, group_id, sort_order` + userDirectionCols

func ListUsers(d *sql.DB) ([]*User, error) {
	users, err := queryAll(d, `SELECT `+userPublicCols+` FROM users ORDER BY sort_order, id`, scanUserPublic)
	if err != nil {
		return nil, err
	}
	if err := attachTrafficDisplay(d, users); err != nil {
		return nil, err
	}
	return users, nil
}

// ReorderUsers assigns sort_order to match the given id sequence (1-based).
// IDs absent from the list keep their previous order value.
func ReorderUsers(d *sql.DB, ids []int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range ids {
		if _, err := tx.Exec(`UPDATE users SET sort_order=? WHERE id=?`, i+1, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func SetUserDisabled(d *sql.DB, id int64, disabled bool, reason string) error {
	v := 0
	if disabled {
		v = 1
	}
	_, err := d.Exec(`UPDATE users SET disabled=?, disable_reason=? WHERE id=?`, v, reason, id)
	return err
}

func DeleteUser(d *sql.DB, id int64) error {
	_, err := d.Exec(`DELETE FROM users WHERE id=?`, id)
	return err
}

func GetUserByUsername(d *sql.DB, username string) (*User, error) {
	u, err := scanUser(d.QueryRow(`SELECT `+userCols+` FROM users WHERE username = ?`, username))
	if err != nil {
		return nil, err
	}
	if err := attachTrafficDisplay(d, []*User{u}); err != nil {
		return nil, err
	}
	return u, nil
}

func GetUserByID(d *sql.DB, id int64) (*User, error) {
	u, err := scanUser(d.QueryRow(`SELECT `+userCols+` FROM users WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	if err := attachTrafficDisplay(d, []*User{u}); err != nil {
		return nil, err
	}
	return u, nil
}

// GetUsersByIDs returns a map of users keyed by ID for the given set of IDs.
func GetUsersByIDs(d *sql.DB, ids []int64) (map[int64]*User, error) {
	if len(ids) == 0 {
		return map[int64]*User{}, nil
	}
	ph := strings.Repeat("?,", len(ids)-1) + "?"
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := d.Query(`SELECT `+userCols+` FROM users WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[int64]*User, len(ids))
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		m[u.ID] = u
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	list := make([]*User, 0, len(m))
	for _, u := range m {
		list = append(list, u)
	}
	if err := attachTrafficDisplay(d, list); err != nil {
		return nil, err
	}
	return m, nil
}

func CountUsers(d *sql.DB) (int, error) {
	return count(d, `SELECT COUNT(*) FROM users`)
}

// SetUserLandingSource stores a user's landing-node source. Either argument may
// be empty; both empty means the user has no landing source configured.
func SetUserLandingSource(d *sql.DB, id int64, subURL, uris string) error {
	_, err := d.Exec(`UPDATE users SET landing_sub_url=?, landing_uris=? WHERE id=?`, subURL, uris, id)
	return err
}

// RenameUser changes a user's username.
func RenameUser(d *sql.DB, id int64, newUsername string) error {
	_, err := d.Exec(`UPDATE users SET username=? WHERE id=?`, newUsername, id)
	return err
}

// SetUserGroupName moves a user into a folder named groupName, creating the
// folder if needed. Empty name ungroups (group_id=0).
func SetUserGroupName(d *sql.DB, id int64, groupName string) error {
	groupName = strings.TrimSpace(groupName)
	if groupName == "" {
		return SetUserFolder(d, id, 0)
	}
	f, err := EnsureUserFolder(d, groupName)
	if err != nil {
		return err
	}
	return SetUserFolder(d, id, f.ID)
}

// SetUserGroupNamesBatch moves many users into a folder named groupName.
func SetUserGroupNamesBatch(d *sql.DB, ids []int64, groupName string) error {
	groupName = strings.TrimSpace(groupName)
	if groupName == "" {
		return SetUsersFolderBatch(d, ids, 0)
	}
	f, err := EnsureUserFolder(d, groupName)
	if err != nil {
		return err
	}
	return SetUsersFolderBatch(d, ids, f.ID)
}

// UsersByID returns all users keyed by ID in a single query.
func UsersByID(d *sql.DB) (map[int64]*User, error) {
	all, err := ListUsers(d)
	if err != nil {
		return nil, err
	}
	m := make(map[int64]*User, len(all))
	for _, u := range all {
		m[u.ID] = u
	}
	return m, nil
}

// Sessions

func CreateSession(d *sql.DB, userID int64, ttl time.Duration) (string, error) {
	token := RandToken(24)
	_, err := d.Exec(`INSERT INTO sessions(token, user_id, expires_at, created_at) VALUES (?,?,?,?)`,
		HashToken(token), userID, time.Now().Add(ttl).Unix(), now())
	if err != nil {
		return "", err
	}
	return token, nil
}

const userColsQualified = `u.id, u.username, u.pw_hash, u.role, u.disabled, u.disable_reason, u.max_forwards, u.traffic_quota_bytes, u.traffic_reset_days, u.last_traffic_reset_at, u.created_at, u.expires_at, u.speed_limit_mbytes, u.landing_sub_url, u.landing_uris, u.admin_note, u.group_name, u.group_id, u.sort_order, u.unidirectional, u.billing_rate_milli, u.cycle_start, u.cycle_carry, u.cycle_billed, u.total_billed, u.traffic_reset_day`

const userPublicColsQualified = `u.id, u.username, u.role, u.disabled, u.disable_reason, u.max_forwards, u.traffic_quota_bytes, u.traffic_reset_days, u.last_traffic_reset_at, u.created_at, u.expires_at, u.speed_limit_mbytes, u.landing_sub_url, u.landing_uris, u.admin_note, u.group_name, u.group_id, u.sort_order, u.unidirectional, u.billing_rate_milli, u.cycle_start, u.cycle_carry, u.cycle_billed, u.total_billed, u.traffic_reset_day`

func GetSessionUser(d *sql.DB, token string) (*User, error) {
	u, err := scanUser(d.QueryRow(`
		SELECT `+userColsQualified+`
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token = ? AND s.expires_at > strftime('%s','now')`, HashToken(token)))
	if err != nil {
		return nil, err
	}
	if err := attachTrafficDisplay(d, []*User{u}); err != nil {
		return nil, err
	}
	return u, nil
}

func DeleteSession(d *sql.DB, token string) error {
	_, err := d.Exec(`DELETE FROM sessions WHERE token = ?`, HashToken(token))
	return err
}

// Settings

// GetSetting returns the value for a global setting key, or "" if unset (an
// empty string is a valid "not configured" state, not an error).
func GetSetting(d *sql.DB, key string) (string, error) {
	var v string
	err := d.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetSetting upserts a global setting key.
func SetSetting(d *sql.DB, key, value string) error {
	_, err := d.Exec(
		`INSERT INTO settings(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, value)
	return err
}

// Nodes

// CreateNode inserts a node. Only the SHA-256 hash of its secret is
// stored (secret_hashed=1, audit B1) — use CreateNodeWithSecret when
// the caller needs the one-time plaintext for the create response.
func CreateNode(d DBTX, name, address, secret string) (*Node, error) {
	n, _, err := CreateNodeWithSecret(d, name, address, secret)
	return n, err
}

// CreateNodeWithSecret is CreateNode plus the plaintext secret, returned
// exactly once for the create response (the install command is built
// from it; it can never be read back afterwards). An empty secret means
// "generate one" — every agent node needs a credential. A secret that
// another node already uses is rejected (audit C5: shared secrets made
// two nodes authenticate as one).
func CreateNodeWithSecret(d DBTX, name, address, secret string) (*Node, string, error) {
	plaintext := secret
	if plaintext == "" {
		plaintext = RandToken(32)
	}
	// New agent nodes default to both roles (entry|via = 3) so a freshly
	// registered node can be picked as an entry or bound as a middle layer
	// without an extra edit; the numeric literal mirrors NodeRoleEntry|NodeRoleVia.
	res, err := d.Exec(`INSERT INTO nodes(name, address, secret, secret_hashed, roles, port_range, sort_order, created_at)
			VALUES (?,?,?,1,3,?, (SELECT COALESCE(MAX(sort_order),0)+1 FROM nodes), ?)`,
		name, address, hashNodeSecretValue(plaintext), DefaultPortRange, now())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, "", fmt.Errorf("该 Token 已被其他节点使用，请换一个")
		}
		return nil, "", err
	}
	id, _ := res.LastInsertId()
	n, err := GetNode(d, id)
	if err != nil {
		return nil, "", err
	}
	return n, plaintext, nil
}

// ResetNodeSecret generates a fresh secret for a node and returns the
// plaintext once. Only the hash is stored; the old secret stops working
// immediately (the agent must reconnect with the new one).
func ResetNodeSecret(d *sql.DB, id int64) (string, error) {
	plaintext := RandToken(32)
	if _, err := d.Exec(`UPDATE nodes SET secret = ?, secret_hashed=1 WHERE id=?`,
		hashNodeSecretValue(plaintext), id); err != nil {
		return "", err
	}
	return plaintext, nil
}

// NOTE: scanNode and the inline scan in grants.go (ListNodesForUser) read these
// columns in this exact order — keep all three in lockstep when adding a column.
const nodeCols = `id,name,node_type,owner_id,address,secret,relay_host,relay_host_v6,online,agent_version,agent_sha,last_seen,last_apply_at,last_error,last_warning,disabled,local_migrated_at,port_range,created_at,last_upgrade_at,last_upgrade_version,last_upgrade_status,last_upgrade_error,sort_order,relay_host_declared,relay_host_v6_declared,roles,no_direct_exit,backend_ip,cf_sync,cf_zone_id,cf_record_name,cf_last_sync_at,cf_last_error,cf_last_ip,group_id,group_name,remark,expires_at,monthly_cost_cents,last_disconnect_reason,last_disconnect_at,egress_note,resource_warning,egress_ip,egress_ip_probed,egress_ip_probed_at,egress_ip_observed,egress_ip_observed_at,traffic_pack_bytes,traffic_reset_day`

func GetNode(d DBTX, id int64) (*Node, error) {
	row := d.QueryRow(`SELECT `+nodeCols+` FROM nodes WHERE id = ?`, id)
	return scanNode(row)
}

type rowScanner interface{ Scan(...any) error }

func scanNode(r rowScanner) (*Node, error) {
	n := &Node{}
	var disabled, relayHostDeclared, relayHostV6Declared, noDirectExit, cfSync int
	var localMigratedAt, lastSeen sql.NullInt64
	var agentVersion sql.NullString
	var ownerID sql.NullInt64
	var luVersion, luStatus, luError sql.NullString
	if err := r.Scan(
		&n.ID, &n.Name, &n.NodeType, &ownerID, &n.Address, &n.Secret,
		&n.RelayHost, &n.RelayHostV6, &n.Online, &agentVersion, &n.AgentSHA,
		&lastSeen, &n.LastApplyAt, &n.LastError, &n.LastWarning,
		&disabled, &localMigratedAt, &n.PortRange, &n.CreatedAt,
		&n.LastUpgradeAt, &luVersion, &luStatus, &luError,
		&n.SortOrder,
		&relayHostDeclared, &relayHostV6Declared, &n.Roles, &noDirectExit,
		&n.BackendIP, &cfSync, &n.CFZoneID, &n.CFRecordName,
		&n.CFLastSyncAt, &n.CFLastError, &n.CFLastIP,
		&n.GroupID, &n.GroupName, &n.Remark, &n.ExpiresAt, &n.MonthlyCostCents,
		&n.LastDisconnectReason, &n.LastDisconnectAt, &n.EgressNote, &n.ResourceWarning,
		&n.EgressIP, &n.EgressIPProbed, &n.EgressIPProbedAt,
		&n.EgressIPObserved, &n.EgressIPObservedAt,
		&n.TrafficPackBytes, &n.TrafficResetDay,
	); err != nil {
		return nil, err
	}
	n.Disabled = disabled == 1
	n.NoDirectExit = noDirectExit == 1
	n.RelayHostDeclared = relayHostDeclared == 1
	n.RelayHostV6Declared = relayHostV6Declared == 1
	n.CFSync = cfSync == 1
	if ownerID.Valid {
		v := ownerID.Int64
		n.OwnerID = &v
	}
	if localMigratedAt.Valid {
		v := localMigratedAt.Int64
		n.LocalMigratedAt = &v
	}
	if lastSeen.Valid {
		v := lastSeen.Int64
		n.LastSeen = &v
	}
	if agentVersion.Valid {
		n.AgentVersion = agentVersion.String
	}
	n.LastUpgradeVersion = luVersion.String
	n.LastUpgradeStatus = luStatus.String
	n.LastUpgradeError = luError.String
	return n, nil
}

// NodeCFFields is the CF DNS block for a line node (mirrors node_repo).
type NodeCFFields struct {
	BackendIP    string
	CFSync       bool
	CFZoneID     string
	CFRecordName string
}

// UpdateNodeCFFields writes the CF config block without touching relay_host.
func UpdateNodeCFFields(d *sql.DB, id int64, cf NodeCFFields) error {
	sync := 0
	if cf.CFSync {
		sync = 1
	}
	_, err := d.Exec(`UPDATE nodes SET backend_ip=?, cf_sync=?, cf_zone_id=?, cf_record_name=? WHERE id=?`,
		strings.TrimSpace(cf.BackendIP), sync, strings.TrimSpace(cf.CFZoneID), strings.TrimSpace(cf.CFRecordName), id)
	return err
}

// UpdateNodeEgressIP writes the admin's manual egress override. An empty
// value clears the override, returning the node to its probed egress.
func UpdateNodeEgressIP(d *sql.DB, id int64, ip string) error {
	_, err := d.Exec(`UPDATE nodes SET egress_ip=? WHERE id=?`, strings.TrimSpace(ip), id)
	return err
}

// SetNodeEgressProbed records the agent's latest self-probed outbound IPv4
// from its hello, with the time it was reported.
func SetNodeEgressProbed(d *sql.DB, id int64, ip string, at int64) error {
	_, err := d.Exec(`UPDATE nodes SET egress_ip_probed=?, egress_ip_probed_at=? WHERE id=?`,
		strings.TrimSpace(ip), at, id)
	return err
}

// SetNodeEgressObserved records the source address of the agent's control
// connection as observed by the panel (hello and heartbeat), with the
// time it was seen. Callers store public IPv4 values only.
func SetNodeEgressObserved(d *sql.DB, id int64, ip string, at int64) error {
	_, err := d.Exec(`UPDATE nodes SET egress_ip_observed=?, egress_ip_observed_at=? WHERE id=?`,
		strings.TrimSpace(ip), at, id)
	return err
}

// SetNodeCFSyncResult records the outcome of a Cloudflare DNS push for a node.
func SetNodeCFSyncResult(d *sql.DB, id int64, ok bool, ip, errMsg string) error {
	if ok {
		_, err := d.Exec(`UPDATE nodes SET cf_last_sync_at=?, cf_last_error='', cf_last_ip=? WHERE id=?`,
			time.Now().Unix(), strings.TrimSpace(ip), id)
		return err
	}
	_, err := d.Exec(`UPDATE nodes SET cf_last_error=? WHERE id=?`, strings.TrimSpace(errMsg), id)
	return err
}

func ListNodes(d *sql.DB) ([]*Node, error) {
	return queryAll(d, `SELECT `+nodeCols+` FROM nodes ORDER BY sort_order, id`, scanNode)
}

// ListNodesByIDs loads the given nodes. An empty id list returns nil.
func ListNodesByIDs(d *sql.DB, ids []int64) ([]*Node, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out []*Node
	for _, part := range chunkInt64s(ids, inClauseChunk) {
		ph, args := placeholderList(part)
		rows, err := queryAll(d, `SELECT `+nodeCols+` FROM nodes WHERE id IN (`+ph+`) ORDER BY sort_order, id`, scanNode, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// AttachCompositeStructure fills EntryRelayHost, EntryRelayHostV6,
// ExitRelayHostV6, and Hops on composite nodes in granted. It loads direct
// children plus extraIDs (physical hops a rule view must name). The returned
// map holds the granted pointers and those extra nodes. Online status is
// left as stored: relay hosts are the child's own columns, so one level of
// children is enough.
func AttachCompositeStructure(d *sql.DB, granted []*Node, extraIDs []int64) (map[int64]*Node, error) {
	byID := make(map[int64]*Node, len(granted)+len(extraIDs))
	for _, n := range granted {
		if n != nil {
			byID[n.ID] = n
		}
	}
	missing := make([]int64, 0, len(extraIDs))
	seen := map[int64]bool{}
	addMissing := func(id int64) {
		if id == 0 || byID[id] != nil || seen[id] {
			return
		}
		seen[id] = true
		missing = append(missing, id)
	}
	for _, id := range extraIDs {
		addMissing(id)
	}
	loaded, err := ListNodesByIDs(d, missing)
	if err != nil {
		return nil, err
	}
	for _, n := range loaded {
		byID[n.ID] = n
	}
	compositeIDs := make([]int64, 0)
	for _, n := range byID {
		if n.NodeType == "composite" {
			compositeIDs = append(compositeIDs, n.ID)
		}
	}
	hops, err := ListNodeHopsByNodeIDs(d, compositeIDs)
	if err != nil {
		return nil, err
	}
	missing = missing[:0]
	seen = map[int64]bool{}
	for _, h := range hops {
		addMissing(h.HopNodeID)
	}
	kids, err := ListNodesByIDs(d, missing)
	if err != nil {
		return nil, err
	}
	for _, n := range kids {
		byID[n.ID] = n
	}
	all := make([]*Node, 0, len(byID))
	for _, n := range byID {
		all = append(all, n)
	}
	resolveCompositeRelayStack(all, hops)
	resolveCompositeHops(all, hops)
	return byID, nil
}

// ReorderNodes assigns sort_order to match the given id sequence (1-based).
// IDs absent from the list keep their previous order value, so a partial list
// still places the listed nodes ahead in the given order.
func ReorderNodes(d *sql.DB, ids []int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range ids {
		if _, err := tx.Exec(`UPDATE nodes SET sort_order=? WHERE id=?`, i+1, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ResolveCompositeAll resolves online status, relay stack, and child hops for
// composite nodes in a single node_hops query. Use it when a response needs
// more than one of these derived fields; the individual functions remain for
// callers that only need one.
func ResolveCompositeAll(d *sql.DB, nodes []*Node) {
	hasComposite := false
	for _, n := range nodes {
		if n.NodeType == "composite" {
			hasComposite = true
			break
		}
	}
	if !hasComposite {
		return
	}
	hops, err := ListAllNodeHops(d)
	if err != nil {
		return
	}
	resolveCompositeOnline(nodes, hops)
	resolveCompositeRelayStack(nodes, hops)
	resolveCompositeHops(nodes, hops)
}

// ResolveCompositeOnline derives the Online field of composite nodes from their
// children: a composite is online only when every child is reachable (online
// and not disabled), and offline if any child is offline or it has no children.
// Composite nodes have no agent of their own, so their stored online column is
// always 0 — this aggregation is the only source of truth for their status.
func ResolveCompositeOnline(d *sql.DB, nodes []*Node) {
	hasComposite := false
	for _, n := range nodes {
		if n.NodeType == "composite" {
			hasComposite = true
			break
		}
	}
	if !hasComposite {
		return
	}
	hops, err := ListAllNodeHops(d)
	if err != nil {
		return
	}
	resolveCompositeOnline(nodes, hops)
}

// ResolveCompositeRelayStack fills each composite node's EntryRelayHost/
// EntryRelayHostV6/ExitRelayHostV6 from its hop chain's first and last node —
// see the Node struct's doc comment for why these aren't real columns.
func ResolveCompositeRelayStack(d *sql.DB, nodes []*Node) {
	hops, err := ListAllNodeHops(d)
	if err != nil {
		return
	}
	resolveCompositeRelayStack(nodes, hops)
}

// resolveCompositeRelayStack is the pure aggregation, split out so tests
// don't need a DB. hops must already be ordered by (node_id, position) —
// ListAllNodeHops guarantees this — so chain[0]/chain[len-1] are the first
// and last hop of each composite.
func resolveCompositeRelayStack(nodes []*Node, hops []*NodeHop) {
	byID := make(map[int64]*Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	chains := make(map[int64][]*NodeHop)
	for _, h := range hops {
		chains[h.NodeID] = append(chains[h.NodeID], h)
	}
	for _, n := range nodes {
		if n.NodeType != "composite" {
			continue
		}
		chain := chains[n.ID]
		if len(chain) == 0 {
			continue
		}
		if first := byID[chain[0].HopNodeID]; first != nil {
			n.EntryRelayHost = first.RelayHost
			n.EntryRelayHostV6 = first.RelayHostV6
		}
		if last := byID[chain[len(chain)-1].HopNodeID]; last != nil {
			n.ExitRelayHostV6 = last.RelayHostV6
		}
	}
}

// ResolveCompositeHops fills each composite node's Hops with its ordered member
// child nodes (resolved to name/type), so the UI can flatten a composite into
// its physical chain. See the Node struct's doc comment for why Hops isn't a
// real column.
func ResolveCompositeHops(d *sql.DB, nodes []*Node) {
	hasComposite := false
	for _, n := range nodes {
		if n.NodeType == "composite" {
			hasComposite = true
			break
		}
	}
	if !hasComposite {
		return
	}
	hops, err := ListAllNodeHops(d)
	if err != nil {
		return
	}
	resolveCompositeHops(nodes, hops)
}

// resolveCompositeHops is the pure aggregation, split out so tests don't need a
// DB. hops must be ordered by (node_id, position) — ListAllNodeHops guarantees
// this — so each composite's member list comes out in chain order.
func resolveCompositeHops(nodes []*Node, hops []*NodeHop) {
	byID := make(map[int64]*Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	chains := make(map[int64][]*NodeHop)
	for _, h := range hops {
		chains[h.NodeID] = append(chains[h.NodeID], h)
	}
	for _, n := range nodes {
		if n.NodeType != "composite" {
			continue
		}
		chain := chains[n.ID]
		members := make([]NodeChildHop, 0, len(chain))
		for _, h := range chain {
			m := NodeChildHop{NodeID: h.HopNodeID, Mode: h.Mode}
			if child := byID[h.HopNodeID]; child != nil {
				m.Name = child.Name
				m.NodeType = child.NodeType
				m.Online = child.Online
				m.Disabled = child.Disabled
			}
			members = append(members, m)
		}
		n.Hops = members
	}
}

// resolveCompositeOnline is the pure aggregation: a composite is online only
// when it has children and every child is reachable (online and not disabled).
func resolveCompositeOnline(nodes []*Node, hops []*NodeHop) {
	effective := make(map[int64]bool, len(nodes))
	for _, n := range nodes {
		effective[n.ID] = n.Online == 1 && !n.Disabled
	}
	children := make(map[int64][]int64)
	for _, h := range hops {
		children[h.NodeID] = append(children[h.NodeID], h.HopNodeID)
	}
	for _, n := range nodes {
		if n.NodeType != "composite" {
			continue
		}
		kids := children[n.ID]
		online := len(kids) > 0
		for _, id := range kids {
			if !effective[id] {
				online = false
				break
			}
		}
		if online {
			n.Online = 1
		} else {
			n.Online = 0
		}
	}
}

func RenameNode(d *sql.DB, id int64, name string) error {
	_, err := d.Exec(`UPDATE nodes SET name=? WHERE id=?`, name, id)
	return err
}

func DeleteNode(d *sql.DB, id int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM traffic_node WHERE node_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM nodes WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateNodeRelayHost sets a node's data-plane reachable address (empty clears
// it). Validation of the value (IPv4 / hostname) is the caller's job.
func UpdateNodeRelayHost(d *sql.DB, id int64, relayHost string) error {
	_, err := d.Exec(`UPDATE nodes SET relay_host=? WHERE id=?`, relayHost, id)
	return err
}

func UpdateNodeRelayHostV6(d *sql.DB, id int64, relayHostV6 string) error {
	_, err := d.Exec(`UPDATE nodes SET relay_host_v6=? WHERE id=?`, relayHostV6, id)
	return err
}

func UpdateNodeRateMultiplier(d DBTX, id int64, mult float64) error {
	return fmt.Errorf("节点计费倍率已取消")
}

func UpdateNodeUnidirectional(d DBTX, id int64, uni bool) error {
	return fmt.Errorf("节点单向已取消，单向只在用户上")
}

func UpdateNodeRoles(d *sql.DB, id, roles int64) error {
	_, err := d.Exec(`UPDATE nodes SET roles=? WHERE id=?`, roles, id)
	return err
}

func UpdateNodeNoDirectExit(d *sql.DB, id int64, v bool) error {
	n := 0
	if v {
		n = 1
	}
	_, err := d.Exec(`UPDATE nodes SET no_direct_exit=? WHERE id=?`, n, id)
	return err
}

// UpdateNodePortRange sets a node's port_range spec. An empty string resets to
// the default range. Callers must validate with ValidatePortRange first.
func UpdateNodePortRange(d DBTX, id int64, portRange string) error {
	if portRange == "" {
		portRange = DefaultPortRange
	}
	_, err := d.Exec(`UPDATE nodes SET port_range=? WHERE id=?`, portRange, id)
	return err
}

func SetNodeRelayHostDeclared(d *sql.DB, id int64, declared bool) error {
	v := 0
	if declared {
		v = 1
	}
	_, err := d.Exec(`UPDATE nodes SET relay_host_declared=? WHERE id=?`, v, id)
	return err
}

func SetNodeRelayHostV6Declared(d *sql.DB, id int64, declared bool) error {
	v := 0
	if declared {
		v = 1
	}
	_, err := d.Exec(`UPDATE nodes SET relay_host_v6_declared=? WHERE id=?`, v, id)
	return err
}

// RecordUpgradeResult stores the outcome of the most recent upgrade push to a
// node. status is "acked" (daemon accepted and is restarting) or "error"
// (send/ack failure); errText is empty on acked. It overwrites the previous
// record — only the latest attempt is kept.
func RecordUpgradeResult(d DBTX, nodeID int64, version, status, errText string) error {
	_, err := d.Exec(
		`UPDATE nodes SET last_upgrade_at=?, last_upgrade_version=?, last_upgrade_status=?, last_upgrade_error=? WHERE id=?`,
		now(), version, status, errText, nodeID)
	return err
}

// Rules

// exit_uri exists as a column (migration 0010) but is no longer read or
// written: user proxy URIs are kept client-side only, so the column is left
// out of the projection rather than dropped (dropping needs a table rebuild).
// bandwidth_mbps is likewise dead (shaping moved to the per-grant rate limit
// on user_nodes) and stays out of the projection.
const ruleCols = `id,node_id,owner_id,name,proto,exit_host,exit_port,entry_listen_port,comment,disabled,created_at,entry_family,via_node_ids`

func scanRule(r rowScanner) (*Rule, error) {
	rl := &Rule{}
	var disabled int
	var viaJSON string
	if err := r.Scan(&rl.ID, &rl.NodeID, &rl.OwnerID, &rl.Name, &rl.Proto, &rl.ExitHost, &rl.ExitPort, &rl.EntryListenPort, &rl.Comment, &disabled, &rl.CreatedAt, &rl.EntryFamily, &viaJSON); err != nil {
		return nil, err
	}
	rl.Disabled = disabled == 1
	rl.ViaNodeIDs = decodeViaNodeIDs(viaJSON)
	return rl, nil
}

const ruleHopCols = `id,rule_id,position,node_id,proto,listen_port,target_host,target_port,mode,comment,via_node_id,hop_key`

// ListRuleHopsByRuleIDs loads all requested rule hops in one ordered query.
// List endpoints use this instead of issuing a pair of queries per rule.
func ListRuleHopsByRuleIDs(d DBTX, ruleIDs []int64) (map[int64][]*RuleHop, error) {
	out := make(map[int64][]*RuleHop, len(ruleIDs))
	if len(ruleIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(ruleIDs))
	args := make([]any, len(ruleIDs))
	for i, id := range ruleIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := d.Query(`SELECT `+ruleHopCols+` FROM rule_hops WHERE rule_id IN (`+strings.Join(placeholders, ",")+") ORDER BY rule_id, position", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		h, err := scanRuleHop(rows)
		if err != nil {
			return nil, err
		}
		out[h.RuleID] = append(out[h.RuleID], h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanRuleHop(r rowScanner) (*RuleHop, error) {
	h := &RuleHop{}
	if err := r.Scan(&h.ID, &h.RuleID, &h.Position, &h.NodeID, &h.Proto, &h.ListenPort, &h.TargetHost, &h.TargetPort, &h.Mode, &h.Comment, &h.ViaNodeID, &h.HopKey); err != nil {
		return nil, err
	}
	return h, nil
}

func DeleteRulesForUser(d *sql.DB, userID int64) ([]int64, error) {
	TouchDataEpoch()
	nodes, err := DistinctUserNodes(d, userID)
	if err != nil {
		return nil, err
	}
	if _, err := d.Exec(`DELETE FROM rules WHERE owner_id=?`, userID); err != nil {
		return nil, err
	}
	return nodes, nil
}

func DistinctUserNodes(d *sql.DB, userID int64) ([]int64, error) {
	return queryInt64s(d, `SELECT DISTINCT rh.node_id FROM rule_hops rh JOIN rules r ON r.id = rh.rule_id WHERE r.owner_id=?`, userID)
}

// ExpiredUserNodeIDs returns the distinct node IDs that have rule_hops
// owned by users whose expires_at is in the past. Only non-disabled users
// are included — disabled users are already filtered by other paths.
func ExpiredUserNodeIDs(d *sql.DB) ([]int64, error) {
	return queryInt64s(d, `
		SELECT DISTINCT rh.node_id
		FROM rule_hops rh
		JOIN rules r ON r.id = rh.rule_id
		JOIN users u ON u.id = r.owner_id
		WHERE u.disabled = 0
		  AND u.expires_at IS NOT NULL
		  AND u.expires_at > 0
		  AND u.expires_at < strftime('%s','now')`)
}

func ActiveRuleHopsForPush(d *sql.DB, nodeID int64) ([]*RuleHop, error) {
	// Account quota reads cycle_billed. Line and exit quotas read cycle_raw,
	// which is raw bytes and is not scaled by the billing rate.
	//
	// One exclusion set replaces six correlated NOT EXISTS probes. Any exhausted
	// per-grant segment drops the whole rule. Ownerless rules survive the user
	// joins (they match nothing) and are excluded only when the rule itself is
	// disabled. NOT IN of an empty set excludes nothing; rule_id is never NULL.
	q := `WITH excluded(id) AS (
		  SELECT r.id FROM rules r WHERE r.disabled = 1
		  UNION
		  SELECT r.id FROM rules r JOIN users u ON u.id = r.owner_id
		  WHERE u.disabled = 1 OR (u.expires_at IS NOT NULL AND u.expires_at > 0 AND u.expires_at < strftime('%s','now'))
		  UNION
		  SELECT r.id FROM rules r JOIN users u ON u.id = r.owner_id
		  WHERE u.traffic_quota_bytes > 0
		    AND u.cycle_billed >= u.traffic_quota_bytes
		  UNION
		  SELECT rh2.rule_id FROM rule_hops rh2
		  JOIN rules r2 ON r2.id = rh2.rule_id
		  JOIN user_nodes un ON un.user_id = r2.owner_id AND un.node_id = rh2.via_node_id
		  WHERE un.traffic_quota_bytes > 0
		    AND un.cycle_raw >= un.traffic_quota_bytes
		  UNION
		  SELECT r4.id FROM rules r4
		  JOIN user_landing_exits ule ON ule.user_id = r4.owner_id
		    AND ule.host = r4.exit_host AND ule.port = r4.exit_port
		  WHERE ule.present = 1
		    AND ule.quota_bytes > 0
		    AND ule.cycle_raw >= ule.quota_bytes
		  UNION
		  SELECT r5.id FROM rules r5
		  JOIN user_landing_exits ule2 ON ule2.user_id = r5.owner_id
		    AND ule2.host = r5.exit_host AND ule2.port = r5.exit_port
		  WHERE ule2.expires_at > 0
		    AND ule2.expires_at <= strftime('%s','now')
		)
		SELECT ` + ruleHopCols + ` FROM rule_hops rh
		WHERE rh.node_id=?
		  AND rh.rule_id NOT IN (SELECT id FROM excluded)
		ORDER BY rh.listen_port`
	return queryAll(d, q, scanRuleHop, nodeID)
}

func RuleHopMapByNode(d *sql.DB, nodeID int64) (map[string]*RuleHop, error) {
	hops, err := queryAll(d, `SELECT `+ruleHopCols+` FROM rule_hops WHERE node_id=? ORDER BY listen_port`, scanRuleHop, nodeID)
	if err != nil {
		return nil, err
	}
	m := make(map[string]*RuleHop, len(hops))
	for _, h := range hops {
		// A tcp+udp hop is reported by the daemon either as one tcp+udp sample
		// (kernel mode) or as separate tcp and udp samples (userspace mode, where
		// Partition splits it into a udp kernel DNAT + a tcp userspace relay).
		// Register every key that can carry this hop's bytes so applyCounters
		// sums them into the same row. Cross-proto port occupancy guarantees no
		// two hops on a node share an overlapping (proto, port), so keys stay unique.
		for _, key := range hopCounterKeys(h.Proto, h.ListenPort) {
			m[key] = h
		}
	}
	return m, nil
}

// hopCounterKeys returns the proto/port counter keys a hop may receive samples
// under. The daemon reports a kernel aggregate sample under the literal proto
// (e.g. "tcp+udp/port" via th dport) and, when forward.Partition splits the
// hop, separate per-namespace samples (tcp userspace + udp kernel). So a
// tcp+udp hop fans in to tcp+udp, tcp, and udp; anything else uses its own
// proto only. Derived from protoNamespaces so its key set stays a subset of
// overlappingProtos — cross-proto port occupancy then guarantees no two hops on
// a node ever produce the same key.
func hopCounterKeys(proto string, port int) []string {
	seen := map[string]bool{}
	var protos []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			protos = append(protos, p)
		}
	}
	add(proto)
	for _, ns := range protoNamespaces(proto) {
		add(ns)
	}
	out := make([]string, len(protos))
	for i, p := range protos {
		out[i] = fmt.Sprintf("%s/%d", p, port)
	}
	return out
}

func ListRuleHopsByNode(d *sql.DB, nodeID int64) ([]*RuleHop, error) {
	return queryAll(d, `SELECT `+ruleHopCols+` FROM rule_hops WHERE node_id=? ORDER BY rule_id, position`, scanRuleHop, nodeID)
}

func ListRuleHopsByCompositeNode(d *sql.DB, compositeNodeID int64) ([]*RuleHop, error) {
	return queryAll(d, `SELECT `+ruleHopCols+` FROM rule_hops WHERE rule_id IN (SELECT id FROM rules WHERE node_id=?) ORDER BY rule_id, position`, scanRuleHop, compositeNodeID)
}

// AddUserTraffic adds delta to the account's billed counters. Callers that
// still pass a raw byte count are treated as already billed at 1x.
func AddUserTraffic(d *sql.DB, id int64, delta int64) error {
	_, err := d.Exec(`UPDATE users SET cycle_billed = cycle_billed + ?, total_billed = total_billed + ? WHERE id=?`, delta, delta, id)
	return err
}

// ResetUserTraffic zeroes the current cycle counter only. Enabling a user is a
// separate action (toggle) so an admin can clear usage without lifting a
// disable, and vice versa. Lifetime billed stays.
func ResetUserTraffic(d *sql.DB, id int64) error {
	_, err := d.Exec(`UPDATE users SET cycle_billed = 0, cycle_carry = 0 WHERE id=?`, id)
	return err
}

// Audit

func WriteAudit(d *sql.DB, userID int64, action, target, payload string) error {
	_, err := d.Exec(`INSERT INTO audit_logs(user_id, action, target, payload, at) VALUES (?,?,?,?,?)`,
		userID, action, target, payload, now())
	if err != nil {
		// Audit failure must be visible to operators even though audit logging is
		// intentionally best-effort for the business operation that already
		// committed. Returning the error also lets stricter callers surface it.
		log.Printf("audit: write action=%s target=%s: %v", action, target, err)
	}
	return err
}

// NodeIDsByNames resolves a slice of node names to their database IDs. Names
// that do not exist in the nodes table are silently omitted from the result so
// the caller can report them as skipped rather than treating them as errors.
func NodeIDsByNames(d *sql.DB, names []string) (map[string]int64, error) {
	out := make(map[string]int64, len(names))
	if len(names) == 0 {
		return out, nil
	}
	ph := strings.Repeat("?,", len(names)-1) + "?"
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = name
	}
	rows, err := d.Query(`SELECT name, id FROM nodes WHERE name IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var id int64
		if err := rows.Scan(&name, &id); err != nil {
			return nil, err
		}
		out[name] = id
	}
	return out, rows.Err()
}

// Agent-dialer helpers

// UpsertSelfNode ensures the panel's built-in self-node exists and is marked
// online. The partial unique index idx_nodes_self guarantees there is at most
// one row with node_type='self', so re-running on every boot is safe.
func UpsertSelfNode(d *sql.DB) (*Node, error) {
	_, err := d.Exec(`
		INSERT INTO nodes (name, address, secret, node_type, online, last_seen, created_at)
		VALUES ('self', 'unix:///var/run/nft.sock', '', 'self', 1, ?, ?)
		ON CONFLICT(node_type) WHERE node_type='self'
		DO UPDATE SET last_seen=excluded.last_seen, online=1`,
		now(), now())
	if err != nil {
		return nil, err
	}
	// Set owner_id to first admin if not yet assigned.
	_, _ = d.Exec(`UPDATE nodes SET owner_id = (
		SELECT id FROM users WHERE role = 'admin' ORDER BY id LIMIT 1
	) WHERE node_type = 'self' AND owner_id IS NULL`)
	row := d.QueryRow(`SELECT ` + nodeCols + ` FROM nodes WHERE node_type='self'`)
	return scanNode(row)
}

// MarkNodeOnline records a successful hello/heartbeat from an agent and
// refreshes the reported binary version and connect IP.
func MarkNodeOnline(d *sql.DB, id int64, agentVersion, agentSHA, connectIP string) error {
	_, err := d.Exec(
		`UPDATE nodes SET online=1, last_seen=?, agent_version=?, agent_sha=?, last_error=NULL, address=? WHERE id=?`,
		now(), agentVersion, agentSHA, connectIP, id)
	return err
}

// MarkNodeOffline flips a node back to offline when its websocket drops; we
// keep last_seen as-is so the UI can still show "last seen N minutes ago".
func MarkNodeOffline(d *sql.DB, id int64) error {
	_, err := d.Exec(`UPDATE nodes SET online=0 WHERE id=?`, id)
	return err
}

// MarkAllAgentNodesOffline clears online for every agent-managed node. Call on
// panel boot: WebSocket maps are empty after a restart, so any leftover
// online=1 from a previous process is "假在线" until agents re-hello.
// Self/composite rows are left alone (self has no agent; composite online is
// derived from children at read time).
func MarkAllAgentNodesOffline(d *sql.DB) error {
	_, err := d.Exec(`UPDATE nodes SET online=0 WHERE node_type NOT IN ('self','composite')`)
	return err
}

// TouchNodeLastSeen refreshes last_seen and marks the node online. Used on
// agent pings so the UI's "最后心跳" tracks a live session. Setting online=1
// here also undoes a stale demotion: a live socket must not stay offline
// just because an earlier list pass flipped the flag, or later pings would
// stop matching the old "WHERE online=1" and the row would stay gray.
func TouchNodeLastSeen(d *sql.DB, id int64) error {
	_, err := d.Exec(`UPDATE nodes SET last_seen=?, online=1 WHERE id=?`, now(), id)
	return err
}

// nodeStaleOnlineTTL is how long a node may keep online=1 without a fresh
// last_seen before list/dashboard treat it as offline. Must exceed the agent's
// ping interval (10s) plus a couple of missed pings and network jitter.
const nodeStaleOnlineTTL = 45 // seconds

// ApplyStaleOnlinePolicy demotes agent nodes whose last_seen is older than
// nodeStaleOnlineTTL (or missing) from online=1 → 0 in the returned slice.
// Also persists the flip so the next page load does not re-show them green.
// live is the set of node IDs with a hub websocket right now; those stay
// online even when last_seen is stale (a slow ping must not paint a
// connected node offline). nil live demotes every stale row.
// Composite online is re-derived later via ResolveCompositeOnline.
func ApplyStaleOnlinePolicy(d *sql.DB, nodes []*Node, live map[int64]bool) {
	cutoff := now() - nodeStaleOnlineTTL
	var staleIDs []int64
	for _, n := range nodes {
		if n == nil || n.NodeType == "self" || n.NodeType == "composite" {
			continue
		}
		if live[n.ID] {
			continue
		}
		if n.Online != 1 {
			continue
		}
		// last_seen is *int64 in JSON; scan may leave it nil if column null.
		var seen int64
		if n.LastSeen != nil {
			seen = *n.LastSeen
		}
		if seen == 0 || seen < cutoff {
			n.Online = 0
			staleIDs = append(staleIDs, n.ID)
		}
	}
	for _, id := range staleIDs {
		_ = MarkNodeOffline(d, id)
	}
}

// MarkNodeApplied stamps last_apply_at and clears last_error after a
// successful dispatch. Templates render "已同步" when last_apply_at is
// set and last_error is empty. warning carries a non-fatal, dispatch-level
// caveat (e.g. some rules skipped) so the UI can flag "applied, but..." —
// pass "" when the apply had nothing to warn about.
func MarkNodeApplied(d *sql.DB, id int64, warning string) error {
	_, err := d.Exec(`UPDATE nodes SET last_apply_at=?, last_error=NULL, last_warning=? WHERE id=?`, now(), warning, id)
	return err
}

// MarkNodeDispatchError records a dispatch failure so the panel UI can
// flag the node as out-of-sync. last_apply_at is deliberately not touched
// — the admin needs to see both "last successful apply was at T" and
// "but the most recent attempt failed with msg". A newer failed attempt
// supersedes any prior success's skip-state, so last_warning is cleared
// and only the error (red) is shown.
func MarkNodeDispatchError(d *sql.DB, id int64, msg string) error {
	_, err := d.Exec(`UPDATE nodes SET last_error=?, last_warning='' WHERE id=?`, msg, id)
	return err
}

// MarkLocalMigrated stamps nodes.local_migrated_at on the first call; later
// calls are no-ops by design (idempotency anchor for register_local retries).
// Returns (true, nil) when this call did the stamping, (false, nil) when the
// node was already marked. The boolean lets callers distinguish first
// registration from a retried one without an extra SELECT.
func MarkLocalMigrated(d *sql.DB, id int64) (bool, error) {
	res, err := d.Exec(`UPDATE nodes SET local_migrated_at=? WHERE id=? AND local_migrated_at IS NULL`, now(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func ToggleNode(d *sql.DB, id int64) error {
	_, err := d.Exec(`UPDATE nodes SET disabled = CASE WHEN disabled = 0 THEN 1 ELSE 0 END WHERE id = ?`, id)
	return err
}

func UpdateNodeOwner(d *sql.DB, id int64, ownerID *int64) error {
	_, err := d.Exec(`UPDATE nodes SET owner_id = ? WHERE id = ?`, ownerID, id)
	return err
}
