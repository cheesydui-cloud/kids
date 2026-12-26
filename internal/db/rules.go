package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"time"

	"nft/internal/netguard"
)

// DBTX is satisfied by both *sql.DB and *sql.Tx so rule helpers can run either
// standalone or inside a regeneration transaction.
type DBTX interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// DefaultPortRange is the fallback chain-hop port range when a node has no
// explicit port_range. The start/end port picker lives in internal/portutil so
// the daemon can allocate ports without importing this sqlite-backed package.
const DefaultPortRange = "10001-60000"

// ParsePortRange parses a composite port spec like "10001-19999,23333,40000-42000"
// into individual (start, end) segments. A single port becomes (p, p).
// An empty string is treated as DefaultPortRange.
func ParsePortRange(spec string) ([][2]int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		spec = DefaultPortRange
	}
	parts := strings.Split(spec, ",")
	segments := make([][2]int, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if idx := strings.Index(part, "-"); idx >= 0 {
			lo, err := strconv.Atoi(strings.TrimSpace(part[:idx]))
			if err != nil {
				return nil, fmt.Errorf("invalid port %q in range", part[:idx])
			}
			hi, err := strconv.Atoi(strings.TrimSpace(part[idx+1:]))
			if err != nil {
				return nil, fmt.Errorf("invalid port %q in range", part[idx+1:])
			}
			if lo < 1 || lo > 65535 || hi < 1 || hi > 65535 {
				return nil, fmt.Errorf("port out of 1-65535: %s", part)
			}
			if lo > hi {
				return nil, fmt.Errorf("range start %d > end %d", lo, hi)
			}
			segments = append(segments, [2]int{lo, hi})
		} else {
			p, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("invalid port %q", part)
			}
			if p < 1 || p > 65535 {
				return nil, fmt.Errorf("port out of 1-65535: %d", p)
			}
			segments = append(segments, [2]int{p, p})
		}
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("empty port range")
	}
	return segments, nil
}

// ValidatePortRange checks format validity and returns a human-readable error.
func ValidatePortRange(spec string) error {
	_, err := ParsePortRange(spec)
	return err
}

// PortInRange returns true if port falls within any of the parsed segments.
func PortInRange(port int, segments [][2]int) bool {
	for _, seg := range segments {
		if port >= seg[0] && port <= seg[1] {
			return true
		}
	}
	return false
}

// PickFreePortFromRange picks a random free port from the given segments.
// Returns 0 when every port is occupied.
func PickFreePortFromRange(segments [][2]int, used map[int]bool) int {
	// Calculate total capacity across all segments
	total := 0
	for _, seg := range segments {
		total += seg[1] - seg[0] + 1
	}
	if total <= 0 {
		return 0
	}

	offset := rand.Intn(total)
	for i := 0; i < total; i++ {
		idx := (offset + i) % total
		// Map linear index to a port within segments
		cur := 0
		for _, seg := range segments {
			span := seg[1] - seg[0] + 1
			if idx < cur+span {
				p := seg[0] + (idx - cur)
				if !used[p] {
					return p
				}
				break
			}
			cur += span
		}
	}
	return 0
}

// NormalizeForwardMode keeps the NOT NULL mode column valid: empty or any
// unknown value means kernel. Centralizing it means the kernel default is
// computed in one place across rule creation and the register_local import.
func NormalizeForwardMode(m string) string {
	if m == "userspace" {
		return "userspace"
	}
	return "kernel"
}

// storedProtos enumerates the proto values rule_hops.proto can hold (enforced by
// the table's CHECK constraint). overlappingProtos walks it to find conflicts.
var storedProtos = []string{"tcp", "udp", "tcp+udp"}

// protoNamespaces returns the L4 transport namespaces a forward proto occupies:
// tcp+udp spans both tcp and udp; tcp and udp each span only their own. This is
// the single source of truth that keeps port-occupancy overlap and counter-key
// fan-out (hopCounterKeys) from drifting apart, and mirrors the split
// forward.Partition performs on the daemon.
func protoNamespaces(proto string) []string {
	if proto == "tcp+udp" {
		return []string{"tcp", "udp"}
	}
	return []string{proto}
}

// overlappingProtos returns every stored rule_hops.proto that competes for the
// same listen port as proto: any stored proto whose namespaces intersect this
// one's. So tcp+udp conflicts with tcp, udp, and tcp+udp; a plain tcp hop with
// tcp and tcp+udp; likewise for udp. The server uses this so it never hands out
// a port the daemon's forward.Partition would later reject as overlapping.
func overlappingProtos(proto string) []string {
	want := map[string]bool{}
	for _, ns := range protoNamespaces(proto) {
		want[ns] = true
	}
	var out []string
	for _, cand := range storedProtos {
		for _, ns := range protoNamespaces(cand) {
			if want[ns] {
				out = append(out, cand)
				break
			}
		}
	}
	if len(out) == 0 {
		// Unknown proto (not in storedProtos): fall back to self so the IN clause
		// is never empty.
		out = []string{proto}
	}
	return out
}

// OccupiedPortsOnNode returns every listen port held on (node, proto) in the
// rule_hops table. excludeRuleID>0 drops that rule's own hops so a rule
// regenerating in place doesn't see itself as occupying its ports.
func OccupiedPortsOnNode(d DBTX, nodeID int64, proto string, excludeRuleID int64) (map[int]bool, error) {
	protos := overlappingProtos(proto)
	placeholders := make([]string, len(protos))
	args := make([]any, 0, len(protos)+2)
	args = append(args, nodeID)
	for i, p := range protos {
		placeholders[i] = "?"
		args = append(args, p)
	}
	args = append(args, excludeRuleID)
	q := `SELECT listen_port FROM rule_hops WHERE node_id=? AND proto IN (` +
		strings.Join(placeholders, ",") + `) AND (rule_id IS NULL OR rule_id<>?)`
	out := map[int]bool{}
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p int
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out[p] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// hostPort joins a relay host / exit host with a port for display + targets.
func exitIsIPv6(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() == nil
}

func hostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// EntryAddresses resolves a rule's entry_family against a node's relay
// addresses. entry is the primary address (v4 by default, so existing single
// address consumers like RelayURI rewriting keep working unchanged); entryV6
// is only non-empty for family "both", carrying the second address. A family
// whose relay address is missing yields an empty string for that slot rather
// than a malformed ":port" — the write path validates presence up front, but
// the read path can race a since-cleared node field.
func EntryAddresses(family, relayHost, relayHostV6 string, port int) (entry, entryV6 string) {
	switch family {
	case "v6":
		if relayHostV6 == "" {
			return "", ""
		}
		return hostPort(relayHostV6, port), ""
	case "both":
		if relayHostV6 == "" {
			return hostPort(relayHost, port), ""
		}
		return hostPort(relayHost, port), hostPort(relayHostV6, port)
	default:
		return hostPort(relayHost, port), ""
	}
}

// CountV6EntryRulesOnNode counts rules whose entry hop runs on the node and
// whose entry family requires the node's IPv6 relay address. Guards the
// relay_host_v6 clear: RegenerateRule rejects such rules once the address is
// gone, which would block every subsequent edit of them.
func CountV6EntryRulesOnNode(d DBTX, nodeID int64) (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM rules r
		JOIN rule_hops h ON h.rule_id = r.id AND h.position = 0
		WHERE h.node_id = ? AND r.entry_family IN ('v6','both')`, nodeID).Scan(&n)
	return n, err
}

// HopInput is one ordered hop the caller wants the rule to have. Mode is the
// requested data plane (udp coerces every hop to kernel). DesiredPort, when >0,
// pins this hop's listen_port to an explicit value instead of the
// keep-or-reallocate default; it must be in range and free or RegenerateRule
// fails. Comment, when non-empty, is a user override stored on the hop and
// preserved across future regenerations; empty keeps whatever the hop already
// had, falling back to a generated label.
type HopInput struct {
	NodeID      int64
	Mode        string
	DesiredPort int
	Comment     string
	// ViaNodeID is the logical-segment node this hop belongs to, written to
	// rule_hops.via_node_id. RegenerateRule falls back to the rule's node_id
	// when a caller leaves this 0, so no code path can write 0 provenance.
	ViaNodeID int64
}

// encodeViaNodeIDs/decodeViaNodeIDs marshal the rule's middle-layer path for
// the TEXT column; a broken value decodes to an empty path rather than erroring
// (the chain snapshot in rule_hops still drives the data plane).
func encodeViaNodeIDs(ids []int64) string {
	if len(ids) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(ids)
	return string(b)
}

func decodeViaNodeIDs(s string) []int64 {
	var ids []int64
	if s == "" || json.Unmarshal([]byte(s), &ids) != nil {
		return nil
	}
	return ids
}

// CreateRule inserts the rule header; hops are written by RegenerateRule.
// entry_listen_port starts at 0 until the first regeneration. Callers that
// don't set EntryFamily (e.g. the agent WS create path) get the "v4" default
// normalized here rather than relying on the column's DEFAULT, since the
// INSERT always supplies the column explicitly.
func CreateRule(d DBTX, r *Rule) (int64, error) {
	if r.EntryFamily == "" {
		r.EntryFamily = "v4"
	}
	res, err := d.Exec(`INSERT INTO rules(node_id,owner_id,name,proto,exit_host,exit_port,comment,created_at,entry_family,via_node_ids) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		r.NodeID, r.OwnerID, r.Name, r.Proto, r.ExitHost, r.ExitPort, r.Comment, now(), r.EntryFamily, encodeViaNodeIDs(r.ViaNodeIDs))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func GetRule(d DBTX, id int64) (*Rule, error) {
	return scanRule(d.QueryRow(`SELECT `+ruleCols+` FROM rules WHERE id=?`, id))
}

// UpdateRuleHeader persists editable header fields (node/name/proto/exit).
// node_id is the logical entry node the rule belongs to; switching it goes
// hand in hand with RegenerateRule rebuilding the hops for the new node.
// entry_listen_port is owned by RegenerateRule and not touched here.
func UpdateRuleHeader(d DBTX, r *Rule) error {
	TouchDataEpoch()
	if r.EntryFamily == "" {
		r.EntryFamily = "v4"
	}
	_, err := d.Exec(`UPDATE rules SET node_id=?,owner_id=?,name=?,proto=?,exit_host=?,exit_port=?,comment=?,entry_family=?,via_node_ids=? WHERE id=?`,
		r.NodeID, r.OwnerID, r.Name, r.Proto, r.ExitHost, r.ExitPort, r.Comment, r.EntryFamily, encodeViaNodeIDs(r.ViaNodeIDs), r.ID)
	return err
}

func listRulesWhere(d *sql.DB, where string, args ...any) ([]*Rule, error) {
	q := `SELECT ` + ruleCols + ` FROM rules`
	if where != "" {
		q += " WHERE " + where
	}
	q += ` ORDER BY id`
	return queryAll(d, q, scanRule, args...)
}

func ListAllRules(d *sql.DB) ([]*Rule, error) {
	return listRulesWhere(d, "")
}

// FillRuleTraffic sets each rule's byte fields from its ledger rows. The
// ledger stores the last hop once, so the sum is the rule's traffic.
// Lifetime up and down skip the reserved summary hour. Cycle up and down
// start at the hour that contains cycle_start and include that whole hour,
// including bytes stored before the reset. The account display subtracts
// the reset snapshot; this per-rule figure cannot, because the snapshot is
// not split by rule.
func FillRuleTraffic(d DBTX, rules []*Rule) error {
	if len(rules) == 0 {
		return nil
	}
	ids := make([]int64, len(rules))
	for i, r := range rules {
		ids[i] = r.ID
	}
	bytesByRule := map[int64]int64{}
	billedByRule := map[int64]int64{}
	upByRule := map[int64]int64{}
	downByRule := map[int64]int64{}
	cycleUpByRule := map[int64]int64{}
	cycleDownByRule := map[int64]int64{}
	for _, part := range chunkInt64s(ids, inClauseChunk) {
		ph, args := placeholderList(part)
		rows, err := d.Query(`SELECT t.rule_id,
			COALESCE(SUM(t.up+t.down),0),
			COALESCE(SUM(t.billed),0),
			COALESCE(SUM(CASE WHEN t.hour <> '1970-01-01T00' THEN t.up ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN t.hour <> '1970-01-01T00' THEN t.down ELSE 0 END),0),
			COALESCE(SUM(CASE
				WHEN t.hour <> '1970-01-01T00'
				 AND t.hour >= strftime('%Y-%m-%dT%H', COALESCE(u.cycle_start, 0), 'unixepoch', '+8 hours')
				THEN t.up ELSE 0 END),0),
			COALESCE(SUM(CASE
				WHEN t.hour <> '1970-01-01T00'
				 AND t.hour >= strftime('%Y-%m-%dT%H', COALESCE(u.cycle_start, 0), 'unixepoch', '+8 hours')
				THEN t.down ELSE 0 END),0)
			FROM traffic t
			LEFT JOIN rules r ON r.id = t.rule_id
			LEFT JOIN users u ON u.id = r.owner_id
			WHERE t.rule_id IN (`+ph+`) GROUP BY t.rule_id`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ruleID, bytes, billed, up, down, cycleUp, cycleDown int64
			if err := rows.Scan(&ruleID, &bytes, &billed, &up, &down, &cycleUp, &cycleDown); err != nil {
				rows.Close()
				return err
			}
			bytesByRule[ruleID] = bytes
			billedByRule[ruleID] = billed
			upByRule[ruleID] = up
			downByRule[ruleID] = down
			cycleUpByRule[ruleID] = cycleUp
			cycleDownByRule[ruleID] = cycleDown
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	for _, r := range rules {
		r.TotalBytes = bytesByRule[r.ID]
		r.BilledBytes = billedByRule[r.ID]
		r.ExitBytes = bytesByRule[r.ID]
		r.UpBytes = upByRule[r.ID]
		r.DownBytes = downByRule[r.ID]
		r.CycleUpBytes = cycleUpByRule[r.ID]
		r.CycleDownBytes = cycleDownByRule[r.ID]
	}
	return nil
}

func ListRulesByUser(d *sql.DB, userID int64) ([]*Rule, error) {
	return listRulesWhere(d, "owner_id=?", userID)
}

// ListRulesByOwnerIDs returns rules whose owner_id matches any of the given IDs.
// If ids is empty it falls back to returning all rules.
func ListRulesByOwnerIDs(d *sql.DB, ids []int64) ([]*Rule, error) {
	if len(ids) == 0 {
		return ListAllRules(d)
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return listRulesWhere(d, "owner_id IN ("+strings.Join(placeholders, ",")+")", args...)
}

// RulesByID returns all rules keyed by ID in a single query.
func RulesByID(d *sql.DB) (map[int64]*Rule, error) {
	all, err := listRulesWhere(d, "")
	if err != nil {
		return nil, err
	}
	m := make(map[int64]*Rule, len(all))
	for _, r := range all {
		m[r.ID] = r
	}
	return m, nil
}

// RulesByIDs loads only the given rules into a map, so hot paths that already
// know which rules they touch (e.g. counters for one node) don't scan the whole
// rules table every batch. An empty id set returns an empty map.
func RulesByIDs(d *sql.DB, ids []int64) (map[int64]*Rule, error) {
	m := make(map[int64]*Rule, len(ids))
	if len(ids) == 0 {
		return m, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	all, err := listRulesWhere(d, "id IN ("+strings.Join(placeholders, ",")+")", args...)
	if err != nil {
		return nil, err
	}
	for _, r := range all {
		m[r.ID] = r
	}
	return m, nil
}

// ListRuleHops returns hops for a rule ordered by position.
func ListRuleHops(d DBTX, ruleID int64) ([]*RuleHop, error) {
	return queryAll(d, `SELECT `+ruleHopCols+` FROM rule_hops WHERE rule_id=? ORDER BY position`, scanRuleHop, ruleID)
}

// ListRuleHopsByChain is an alias for ListRuleHops (used by hub dispatch).
func ListRuleHopsByChain(d DBTX, ruleID int64) ([]*RuleHop, error) {
	return ListRuleHops(d, ruleID)
}

// RuleHopNodeIDs returns the distinct physical node IDs a rule currently occupies.
func RuleHopNodeIDs(d DBTX, id int64) ([]int64, error) {
	return queryInt64s(d, `SELECT DISTINCT node_id FROM rule_hops WHERE rule_id=?`, id)
}

// SetRuleDisabled flips rules.disabled. ActiveRuleHopsForPush already omits
// disabled=1, so the next dispatch drops (or restores) the hops without
// deleting the rule.
func SetRuleDisabled(d DBTX, id int64, disabled bool) error {
	v := 0
	if disabled {
		v = 1
	}
	_, err := d.Exec(`UPDATE rules SET disabled=? WHERE id=?`, v, id)
	return err
}

// DeleteRule removes a rule and returns the node IDs whose kernel state must be
// re-dispatched (i.e. the nodes its hops lived on). The ON DELETE CASCADE on
// rule_hops clears the hop rows; we collect nodes first so the caller can
// re-push them after the rules are gone.
func DeleteRule(d *sql.DB, id int64) ([]int64, error) {
	TouchDataEpoch()
	nodes, err := RuleHopNodeIDs(d, id)
	if err != nil {
		return nil, err
	}
	if _, err := d.Exec(`DELETE FROM rules WHERE id=?`, id); err != nil {
		return nil, err
	}
	return nodes, nil
}

func CountRulesForUser(d DBTX, userID int64) (int, error) {
	return count(d, `SELECT COUNT(*) FROM rules WHERE owner_id=?`, userID)
}

// CountAllRules returns the total number of rules.
func CountAllRules(d *sql.DB) (int, error) {
	return count(d, `SELECT COUNT(*) FROM rules`)
}

// RuleCountByNode returns rule counts grouped by entry node, for the dashboard's
// per-node rule tally without shipping the whole rules list to the client.
func RuleCountByNode(d *sql.DB) (map[int64]int, error) {
	rows, err := d.Query(`SELECT node_id, COUNT(*) FROM rules GROUP BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[int64]int{}
	for rows.Next() {
		var nodeID int64
		var c int
		if err := rows.Scan(&nodeID, &c); err != nil {
			return nil, err
		}
		m[nodeID] = c
	}
	return m, rows.Err()
}

// TotalRuleTrafficBytes sums per-rule landing traffic (rules.exit_bytes) across
// all rules, for the dashboard total. This is the raw upload+download volume at
// the final hop, matching the user billing model.
func TotalRuleTrafficBytes(d *sql.DB) (int64, error) {
	var total int64
	err := d.QueryRow(`SELECT COALESCE(SUM(up+down),0) FROM traffic`).Scan(&total)
	return total, err
}

// DeleteRulesForUserNode removes the rules a user owns that enter at nodeID
// (rule.node_id = nodeID, covering both single-node rules and composite rules
// whose composite node is nodeID) and returns the physical node IDs whose
// kernel state must be re-pushed. Used when a node grant is revoked so the
// user's forwarding stops instead of lingering. rule_hops cascade-delete.
func DeleteRulesForUserNode(d *sql.DB, userID, nodeID int64) ([]int64, error) {
	TouchDataEpoch()
	// A rule "uses" a granted logical node when the node is its entry OR one of
	// its middle layers — both surface as rule_hops.via_node_id == nodeID (the
	// entry segment's hops carry via_node_id = the rule's node_id). Matching on
	// via_node_id, not rules.node_id, tears down a via-only rule too, so revoking
	// a middle-layer grant stops the still-running (still-billing) chain.
	ruleIDs, err := queryInt64s(d, `SELECT DISTINCT r.id FROM rules r JOIN rule_hops rh ON rh.rule_id=r.id WHERE r.owner_id=? AND rh.via_node_id=?`, userID, nodeID)
	if err != nil {
		return nil, err
	}
	if len(ruleIDs) == 0 {
		return nil, nil
	}
	ph, args := placeholderList(ruleIDs)
	nodes, err := queryInt64s(d, `SELECT DISTINCT node_id FROM rule_hops WHERE rule_id IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	if _, err := d.Exec(`DELETE FROM rules WHERE id IN (`+ph+`)`, args...); err != nil {
		return nil, err
	}
	return nodes, nil
}

// DeleteRulesUsingNode removes every rule that runs through nodeID — as a
// physical hop, as its entry, or as a middle layer — and returns the OTHER
// physical nodes those rules touched, so their kernel state can be re-pushed
// after the node (and its rules) are gone. Used when a node is deleted: a rule
// can't keep running through a node that no longer exists, and a composite's id
// never appears in rule_hops.node_id, so an FK cascade alone would leave the
// composite's physical children carrying stale kernel rules.
func DeleteRulesUsingNode(d *sql.DB, nodeID int64) ([]int64, error) {
	TouchDataEpoch()
	ruleIDs, err := queryInt64s(d, `SELECT DISTINCT rule_id FROM rule_hops WHERE node_id=? OR via_node_id=?`, nodeID, nodeID)
	if err != nil {
		return nil, err
	}
	if len(ruleIDs) == 0 {
		return nil, nil
	}
	ph, args := placeholderList(ruleIDs)
	// Sibling physical nodes to re-push, excluding the node being deleted (its
	// kernel state goes away with it).
	nodes, err := queryInt64s(d, `SELECT DISTINCT node_id FROM rule_hops WHERE rule_id IN (`+ph+`) AND node_id<>?`, append(append([]any{}, args...), nodeID)...)
	if err != nil {
		return nil, err
	}
	if _, err := d.Exec(`DELETE FROM rules WHERE id IN (`+ph+`)`, args...); err != nil {
		return nil, err
	}
	return nodes, nil
}

// placeholderList builds an "?,?,..." fragment and the matching args slice for
// an IN clause over int64 ids.
func placeholderList(ids []int64) (string, []any) {
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	return strings.Join(ph, ","), args
}

// RulesReferencingNode returns the distinct rule IDs that have a hop on the
// given node. Rule hops bake the next hop's relay_host into their target,
// so when a node's relay_host changes or the node is removed, every rule it
// participates in must be re-materialized.
func RulesReferencingNode(d DBTX, nodeID int64) ([]int64, error) {
	return queryInt64s(d, `SELECT DISTINCT rule_id FROM rule_hops WHERE node_id=?`, nodeID)
}

// FillUserRuleCounts sets each user's RuleCount to the number of rules they own,
// for showing used/total rule quota against MaxForwards.
func FillUserRuleCounts(d DBTX, users []*User) error {
	if len(users) == 0 {
		return nil
	}
	rows, err := d.Query(`SELECT owner_id, COUNT(*) FROM rules WHERE owner_id IS NOT NULL GROUP BY owner_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	countByUser := map[int64]int{}
	for rows.Next() {
		var ownerID int64
		var n int
		if err := rows.Scan(&ownerID, &n); err != nil {
			return err
		}
		countByUser[ownerID] = n
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range users {
		u.RuleCount = countByUser[u.ID]
	}
	return nil
}

// ErrDuplicateChainNode is returned by RegenerateRule when the resolved chain
// visits the same physical node twice (e.g. a composite entry and a via
// sharing a machine). It's a configuration conflict between the entry and
// via selections, not a malformed request, so callers surfacing it over HTTP
// should map it to 409 rather than 400.
var ErrDuplicateChainNode = errors.New("同一节点不能在链路中重复")

// RegenerateRule rewrites rule r's hops for the given ordered hops and returns
// the copyable entry endpoint, the secondary v6 endpoint (non-empty only for
// entry_family "both"), plus the set of nodes whose kernel state must be
// re-dispatched (current hops + previously-touched nodes). Ports are kept
// stable per node across edits; avoid[nodeID]=port forces that node off a
// given port (used by the reallocate-on-conflict flow).
//
// Structural validation only: relay_host present, no repeated node,
// port-range exhaustion, udp=>kernel. Policy (grant ownership, exit CIDR,
// quota) is the caller's responsibility.
// validateRuleExit enforces the shared netguard destination policy on a
// rule's exit at materialization time (audit A1) — the layer every rule
// write path funnels through, including the agent-WS handlers that
// bypass the HTTP save validation. The tier comes from the rule owner's
// role (an admin's own rules get the admin tier; a rule an admin created
// for a user is held to the user's tier — the stricter reading).
//
// A literal IP is always checked. A hostname is checked against every
// answer when it resolves from here; when it does not resolve from the
// panel (split-horizon names, transient DNS), materialization does not
// block — the agent independently refuses to apply the rule until the
// name resolves to allowed addresses, so the fail-closed property holds
// where the traffic would actually flow.
func validateRuleExit(tx DBTX, r *Rule) error {
	tier := netguard.TierUser
	if r.OwnerID.Valid {
		var role string
		if err := tx.QueryRow(`SELECT role FROM users WHERE id=?`, r.OwnerID.Int64).Scan(&role); err == nil {
			tier = netguard.TierForRole(role)
		}
	}
	host := r.ExitHost
	if ip := net.ParseIP(host); ip != nil {
		if err := netguard.CheckIP(ip, tier); err != nil {
			return fmt.Errorf("规则 %q 出口: %v", r.Name, err)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil
	}
	if err := netguard.CheckIPs(ips, tier); err != nil {
		return fmt.Errorf("规则 %q 出口 %q: %v", r.Name, host, err)
	}
	return nil
}

func RegenerateRule(tx DBTX, r *Rule, hops []HopInput, avoid map[int64]int) (string, string, []int64, error) {
	TouchDataEpoch()
	if len(hops) == 0 {
		return "", "", nil, fmt.Errorf("链路至少需要一跳")
	}
	if err := validateRuleExit(tx, r); err != nil {
		return "", "", nil, err
	}

	type resolved struct {
		nodeID      int64
		relayHost   string
		relayHostV6 string
		mode        string
		desiredPort int
		comment     string
		portSegs    [][2]int // parsed from the node's port_range column
		viaNodeID   int64
	}
	rs := make([]resolved, len(hops))
	seen := map[int64]bool{}
	for i, hop := range hops {
		if seen[hop.NodeID] {
			return "", "", nil, ErrDuplicateChainNode
		}
		seen[hop.NodeID] = true

		var name, relay, relayV6, portRange string
		if err := tx.QueryRow(`SELECT name, relay_host, relay_host_v6, port_range FROM nodes WHERE id=?`, hop.NodeID).Scan(&name, &relay, &relayV6, &portRange); err != nil {
			return "", "", nil, fmt.Errorf("节点 %d 不存在", hop.NodeID)
		}
		if relay == "" {
			return "", "", nil, fmt.Errorf("节点 %s 未设置对外地址", name)
		}
		segs, err := ParsePortRange(portRange)
		if err != nil {
			return "", "", nil, fmt.Errorf("节点 %s 端口范围格式错误: %v", name, err)
		}
		mode := NormalizeForwardMode(hop.Mode)
		if r.Proto == "udp" {
			mode = "kernel" // userspace relay is TCP-only
		}
		// A caller that leaves ViaNodeID unset (older call sites, or a hop
		// that has no explicit segment of its own) inherits the rule's entry
		// node so rule_hops.via_node_id is never left at the zero value.
		viaNodeID := hop.ViaNodeID
		if viaNodeID == 0 {
			viaNodeID = r.NodeID
		}
		rs[i] = resolved{nodeID: hop.NodeID, relayHost: relay, relayHostV6: relayV6, mode: mode, desiredPort: hop.DesiredPort, comment: hop.Comment, portSegs: segs, viaNodeID: viaNodeID}
	}

	if exitIsIPv6(r.ExitHost) && rs[len(rs)-1].relayHostV6 == "" {
		var name string
		_ = tx.QueryRow(`SELECT name FROM nodes WHERE id=?`, rs[len(rs)-1].nodeID).Scan(&name)
		return "", "", nil, fmt.Errorf("节点 %s 未设置 IPv6 对外地址，不能转发 IPv6 目标", name)
	}

	// The entry family is derived from what the entry node can serve, not chosen
	// by the caller: a rule exposes an entry endpoint for every IP family its
	// entry node supports. relay_host (v4) is mandatory (checked above), so the
	// only question is whether a v6 entry is also offered. v6 ingress rides the
	// userspace relay (kernel DNAT can't cross address families, and there's no
	// NAT64), which is TCP-only — so a v6 entry is offered only for a plain TCP
	// rule; a udp / tcp+udp rule stays v4-only.
	if rs[0].relayHostV6 != "" && r.Proto == "tcp" {
		r.EntryFamily = "both"
		// Silently run the entry segment in userspace — the only mode that
		// accepts a v6 client and dials onward over v4. Overrides an entry hop
		// left in kernel mode (single-node, composite first child, explicit hop).
		rs[0].mode = "userspace"
	} else {
		r.EntryFamily = "v4"
	}

	// Read existing ports (keyed by node) BEFORE deleting so unchanged nodes keep
	// their port — entry endpoint + installed rules don't churn on edits.
	prev, err := ListRuleHops(tx, r.ID)
	if err != nil {
		return "", "", nil, err
	}
	prevPort := map[int64]int{}
	affected := map[int64]bool{}
	prevHopComment := map[int64]string{}
	for _, h := range prev {
		prevPort[h.NodeID] = h.ListenPort
		affected[h.NodeID] = true
		prevHopComment[h.NodeID] = h.Comment
	}

	if _, err := tx.Exec(`DELETE FROM rule_hops WHERE rule_id=?`, r.ID); err != nil {
		return "", "", nil, err
	}

	ports := make([]int, len(rs))
	for i, h := range rs {
		occ, err := OccupiedPortsOnNode(tx, h.nodeID, r.Proto, r.ID)
		if err != nil {
			return "", "", nil, err
		}
		if av, ok := avoid[h.nodeID]; ok {
			occ[av] = true
		}
		var p int
		if h.desiredPort > 0 {
			var name string
			_ = tx.QueryRow(`SELECT name FROM nodes WHERE id=?`, h.nodeID).Scan(&name)
			if !PortInRange(h.desiredPort, h.portSegs) {
				return "", "", nil, fmt.Errorf("端口 %d 超出节点 %s 允许范围", h.desiredPort, name)
			}
			if occ[h.desiredPort] {
				return "", "", nil, fmt.Errorf("端口 %d 在节点 %s 上已被占用", h.desiredPort, name)
			}
			p = h.desiredPort
		} else {
			p = prevPort[h.nodeID]
			if !(PortInRange(p, h.portSegs) && !occ[p]) {
				p = PickFreePortFromRange(h.portSegs, occ)
				if p == 0 {
					var name string
					_ = tx.QueryRow(`SELECT name FROM nodes WHERE id=?`, h.nodeID).Scan(&name)
					return "", "", nil, fmt.Errorf("节点 %s 端口范围内无可用端口", name)
				}
			}
		}
		ports[i] = p
	}

	for i, h := range rs {
		var targetHost string
		var targetPort int
		if i < len(rs)-1 {
			targetHost = rs[i+1].relayHost
			targetPort = ports[i+1]
		} else {
			targetHost = r.ExitHost
			targetPort = r.ExitPort
		}
		// Custom comment precedence: explicit edit > preserved from the prior
		// hop row > none. rule_hops.comment stores the custom value (empty =
		// none); a generated label carrying the live position is used as fallback.
		hopComment := h.comment
		if hopComment == "" {
			hopComment = prevHopComment[h.nodeID]
		}
		fwdComment := hopComment
		if fwdComment == "" {
			fwdComment = fmt.Sprintf("链路 %s · 第%d跳", r.Name, i+1)
		}
		if _, err := tx.Exec(`INSERT INTO rule_hops(rule_id,position,node_id,proto,listen_port,target_host,target_port,mode,comment,via_node_id,hop_key) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			r.ID, i, h.nodeID, r.Proto, ports[i], targetHost, targetPort, h.mode, fwdComment, h.viaNodeID, NewHopKey()); err != nil {
			return "", "", nil, err
		}
		affected[h.nodeID] = true
	}

	// Freeze each new hop identity. Previous keys stay so a sample tagged
	// before this rebuild can still be billed.
	if err := writeHopMapsForRule(tx, r.ID); err != nil {
		return "", "", nil, err
	}

	// Persist the derived entry_family alongside the port so list/detail reads
	// reflect the family this rule actually serves, not whatever the caller sent.
	if _, err := tx.Exec(`UPDATE rules SET entry_listen_port=?, entry_family=? WHERE id=?`, ports[0], r.EntryFamily, r.ID); err != nil {
		return "", "", nil, err
	}
	r.EntryListenPort = ports[0]

	nodes := make([]int64, 0, len(affected))
	for n := range affected {
		nodes = append(nodes, n)
	}
	entry, entryV6 := EntryAddresses(r.EntryFamily, rs[0].relayHost, rs[0].relayHostV6, ports[0])
	return entry, entryV6, nodes, nil
}

// RuleChainNodeIDs returns, per rule, the ordered physical node ids of its
// hops (position order): the flattened chain from the entry to the hop that
// dials the target. A composite segment already appears expanded into its child
// nodes here — rule_hops stores the physical chain captured when the rule was
// built, so this reflects what is actually deployed rather than the composite's
// current (possibly since-edited) definition.
func RuleChainNodeIDs(d DBTX, ruleIDs []int64) (map[int64][]int64, error) {
	if len(ruleIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ruleIDs))
	args := make([]any, len(ruleIDs))
	for i, id := range ruleIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	q := `SELECT rule_id, node_id FROM rule_hops WHERE rule_id IN (` +
		strings.Join(placeholders, ",") + `) ORDER BY rule_id, position`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[int64][]int64, len(ruleIDs))
	for rows.Next() {
		var rid, nid int64
		if err := rows.Scan(&rid, &nid); err != nil {
			return nil, err
		}
		m[rid] = append(m[rid], nid)
	}
	return m, rows.Err()
}

// ListenPortsOnNodeFromPrev returns the listen ports already deployed on
// toNodeID that a hop on fromNodeID dials (the next hop in a materialized
// rule chain). These are the TCP ports the data plane actually uses.
func ListenPortsOnNodeFromPrev(d DBTX, fromNodeID, toNodeID int64) ([]int, error) {
	rows, err := d.Query(`
		SELECT DISTINCT h2.listen_port
		FROM rule_hops h1
		JOIN rule_hops h2 ON h1.rule_id = h2.rule_id AND h2.position = h1.position + 1
		WHERE h1.node_id=? AND h2.node_id=? AND h2.listen_port>0
		ORDER BY h2.listen_port`, fromNodeID, toNodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ports []int
	seen := map[int]bool{}
	for rows.Next() {
		var p int
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if p <= 0 || seen[p] {
			continue
		}
		seen[p] = true
		ports = append(ports, p)
	}
	return ports, rows.Err()
}

func RuleHopCounts(d DBTX, ruleIDs []int64) (map[int64]int, error) {
	if len(ruleIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ruleIDs))
	args := make([]any, len(ruleIDs))
	for i, id := range ruleIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	q := `SELECT rule_id, COUNT(*) FROM rule_hops WHERE rule_id IN (` +
		strings.Join(placeholders, ",") + `) GROUP BY rule_id`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[int64]int, len(ruleIDs))
	for rows.Next() {
		var rid int64
		var cnt int
		if err := rows.Scan(&rid, &cnt); err != nil {
			return nil, err
		}
		m[rid] = cnt
	}
	return m, rows.Err()
}
