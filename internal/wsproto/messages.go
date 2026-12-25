// Package wsproto defines the JSON message envelope and payload types
// exchanged between the daemon's dialer and the server's hub over
// WebSocket. It carries no I/O — both sides decode/encode through
// encoding/json — so it can be imported from either side without
// dragging in network code.
package wsproto

import (
	"encoding/json"

	"nft/internal/nft"
)

// Type constants. Strings (not iota) so the wire is self-describing
// when debugging with `wscat`/`websocat`.
const (
	TypeHello              = "hello"
	TypeHelloAck           = "hello_ack"
	TypeApplyRuleset       = "apply_ruleset"
	TypeApplyAck           = "apply_ack"
	TypeCounters           = "counters"
	TypeRuleHopEdit        = "rule_hop_edit"
	TypeRuleDelete         = "rule_delete"
	TypeRuleCmdAck         = "rule_cmd_ack"
	TypeRuleCreate         = "rule_create"
	TypeRuleUpdate         = "rule_update"
	TypeMigrateRules       = "migrate_rules"
	TypeUpgrade            = "upgrade"
	TypeUpgradeAck         = "upgrade_ack"
	TypeProbe              = "probe"
	TypeProbeAck           = "probe_ack"
	TypePullLogs           = "pull_logs"
	TypeLogs               = "logs"
	TypeCounterSnapshot    = "counter_snapshot"
	TypeCounterSnapshotAck = "counter_snapshot_ack"
	TypePing               = "ping"
	TypePong               = "pong"
	TypeError              = "error"
	TypeConfigUpdate       = "config_update"
	TypeCellgwConfig       = "cellgw_config"
	TypeCellgwStatus       = "cellgw_status"
	TypeCellgwRestore      = "cellgw_restore"
	TypeCellgwPrecheck     = "cellgw_precheck"
)

// Envelope wraps every frame. ID is required for req/resp pairs
// (hello/hello_ack, apply_ruleset/apply_ack, ping/pong) so the sender
// can match an ack back to its outstanding request; notification frames
// (counters, server-initiated error) leave ID empty.
type Envelope struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type RuleCreate struct {
	Proto      string `json:"proto"`
	ExitHost   string `json:"exit_host"`
	ExitPort   int    `json:"exit_port"`
	ListenPort int    `json:"listen_port"`
	Mode       string `json:"mode"`
	Comment    string `json:"comment"`
	Name       string `json:"name"`
}

type RuleUpdate struct {
	RuleID     int64  `json:"rule_id"`
	Proto      string `json:"proto"`
	ExitHost   string `json:"exit_host"`
	ExitPort   int    `json:"exit_port"`
	ListenPort int    `json:"listen_port"`
	Mode       string `json:"mode"`
	Comment    string `json:"comment"`
	Name       string `json:"name"`
}

type MigrateRules struct {
	Rules []nft.Rule `json:"rules"`
}

type Hello struct {
	NodeToken    string `json:"node_token"`
	AgentVersion string `json:"agent_version"`
	// AgentSHA is the sha256 of the running nft-agent binary — the identity the
	// panel compares against the agent it would push to decide whether a push is
	// needed at all. Empty from agents that predate the split.
	AgentSHA       string `json:"agent_sha,omitempty"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	LastAppliedRev string `json:"last_applied_rev,omitempty"`
	PortRange      string `json:"port_range,omitempty"`
	// ProbedV4/ProbedV6 are this agent's own best-guess outbound address per
	// family, re-probed fresh on every hello. The panel only uses these to
	// seed the family its own connection-observed address didn't cover —
	// see hub.go's fillNodeRelayHosts. Empty from agents that predate this probe.
	ProbedV4 string `json:"probed_v4,omitempty"`
	ProbedV6 string `json:"probed_v6,omitempty"`
	// ControlProxy is the http(s) proxy this hello's websocket actually used.
	// Empty when the dial is direct (including when no_proxy bypasses a
	// configured proxy). The panel must not treat that connection's source
	// address as relay_host: it is the proxy, not this node.
	ControlProxy string `json:"control_proxy,omitempty"`
	// ReachableV4 is a public IPv4 other hops can use to reach this node,
	// discovered off the control path (NIC or cloud metadata). Only meaningful
	// when ControlProxy is set. Never the proxy's own address.
	ReachableV4 string `json:"reachable_v4,omitempty"`
	// DeclaredRelayHost/DeclaredRelayHostV6 are explicit operator-provided
	// addresses (daemon --relay-host/--relay-host-v6), distinct from
	// ProbedV4/ProbedV6 which are the agent's own outbound-route guesses.
	// When present they are authoritative and override whatever is in the
	// DB, unlike ProbedV4/ProbedV6 which only ever seed an empty field —
	// see hub.go's applyDeclaredRelayHosts.
	DeclaredRelayHost   string `json:"declared_relay_host,omitempty"`
	DeclaredRelayHostV6 string `json:"declared_relay_host_v6,omitempty"`
	// LastDisconnectReason/At are the previous control-channel drop, persisted
	// by the agent and sent on the next hello. Empty from agents that predate
	// the field; the panel must not clear a stored reason when they are absent.
	LastDisconnectReason string `json:"last_disconnect_reason,omitempty"`
	LastDisconnectAt     int64  `json:"last_disconnect_at,omitempty"`
	// UpgradeRolledBack is set by a new binary that restored the previous
	// executable after a crash loop, so the panel can show 「升级已回滚」 before
	// that process restarts into the restored binary.
	UpgradeRolledBack bool `json:"upgrade_rolled_back,omitempty"`
}

// HelloAck is the panel's response to Hello. Error == "" means the
// node_token was accepted and NodeID/Name are populated; a non-empty
// Error means the daemon should not proceed (token revoked or unknown).
type HelloAck struct {
	NodeID   int64  `json:"node_id,omitempty"`
	Name     string `json:"name,omitempty"`
	Error    string `json:"error,omitempty"`
	PoolSize int    `json:"pool_size,omitempty"`
	// PanelLeaseSeconds is how long the agent may keep panel-pushed
	// listens after the WebSocket dies. 0 = agent keeps its current
	// value (24h default, or NFT_PANEL_LEASE / last push).
	PanelLeaseSeconds int `json:"panel_lease_seconds,omitempty"`
}

type ApplyRuleset struct {
	Rev   string     `json:"rev"`
	Rules []nft.Rule `json:"rules"`
}

// ApplyAck is the agent's response to apply_ruleset. Peers must
// disambiguate success vs failure using OK *and* Error together:
// OK==true requires Error==""; OK==false requires Error!="". A peer
// that ever sees OK==false && Error=="" (or vice versa) should treat
// the ack as malformed — the OK bool is the load-bearing signal, the
// Error string is human-readable context for it.
type ApplyAck struct {
	Rev     string `json:"rev"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Warning string `json:"warning,omitempty"`
}

// CounterSample is a per-rule traffic delta since the last counters
// frame. The server adds BytesUp/BytesDown to the directional totals;
// the rule is located by (node_id, listen_port, proto) — there is no
// explicit rule_id on the wire because agent restarts re-key the same rule.
type CounterSample struct {
	ListenPort int    `json:"listen_port"`
	Proto      string `json:"proto"`
	// HopKey is the hop identity the agent had for this port before the
	// sample. Empty means the agent had no identity for that port; the
	// panel must not guess one from the port.
	HopKey string `json:"hop_key,omitempty"`
	// CumUp and CumDown are kernel absolute totals. Pointers, not values:
	// a zero total is a real reading, and omitempty on an int64 would drop
	// it so the panel could not tell a cumulative frame from a legacy delta.
	// When either pointer is set the panel diffs against its own cursor and
	// ignores up/down for billing.
	CumUp     *int64 `json:"cum_up,omitempty"`
	CumDown   *int64 `json:"cum_down,omitempty"`
	BytesUp   int64  `json:"up"`
	BytesDown int64  `json:"down"`
	// BytesDelta is the legacy field sent by pre-v0.33 agents that do not
	// distinguish direction. The server falls back to it when up+down is zero.
	BytesDelta int64 `json:"bytes_delta,omitempty"`
}

// Cumulative reports whether this sample carries kernel absolute totals.
// A frame that sets either pointer is cumulative even when the total is zero.
func (s CounterSample) Cumulative() bool {
	return s.CumUp != nil || s.CumDown != nil
}

type Counters struct {
	Samples []CounterSample `json:"samples"`
}

// CounterSnapshot is a read-only picture of kernel totals and the agent's
// hop identity map. It does not advance the agent's sample cursor. Error is
// set when the dataplane could not be read; Samples is then empty and must
// not be treated as a zeroed kernel.
type CounterSnapshot struct {
	Samples []CounterSample   `json:"samples"`
	HopKeys map[string]string `json:"hop_keys,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// RuleHopEdit carries a node's edit to its single hop in a relay rule.
// The hop is located server-side by (rule_id, connection node) — a rule
// can't repeat a node — so neither position nor target rides on the wire.
// Only listen_port/mode/comment are editable; the server recomputes targets
// and uses rule.proto, so the relay skeleton can't be rewritten from a node.
type RuleHopEdit struct {
	RuleID     int64  `json:"rule_id"`
	ListenPort int    `json:"listen_port"`
	Mode       string `json:"mode,omitempty"`
	Comment    string `json:"comment,omitempty"`
}

// RuleDelete asks the server to delete an entire rule (all hops on all
// nodes), identified by RuleID. The requesting node must participate in it.
type RuleDelete struct {
	RuleID int64 `json:"rule_id"`
}

// RuleCmdAck is the server's reply to RuleHopEdit/RuleDelete, matched to
// the request via Envelope.ID. OK==true requires Error=="". Entry is only
// meaningful on a successful RuleHopEdit, where it carries the rule's
// copyable entry endpoint; a RuleDelete ack leaves it empty because the
// deleted rule has no endpoint left to surface. Mirrors ApplyAck's OK+Error
// contract: OK is the load-bearing signal, Error is human context.
type RuleCmdAck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Entry string `json:"entry,omitempty"`
}

type Upgrade struct {
	Version    string `json:"version"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	DownloadAt string `json:"download_at"`
	// Data is retained for protocol compatibility. Current panels send an
	// empty Data and a DownloadAt URL so the agent fetches the binary over
	// HTTP — multi-MB inline WS frames were unreliable on high-latency /
	// domestic reverse links (write timeouts → connection drop mid-upgrade).
	// Agents still accept non-empty Data when present (legacy / offline panels).
	Data []byte `json:"data,omitempty"`
}

type UpgradeAck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type Probe struct {
	Target string `json:"target"`
	// Mode "rtt" measures reachability RTT: TCP connect success or
	// connection-refused still counts (SYN/RST). Empty mode requires a
	// completed connect (existing service probe).
	Mode string `json:"mode,omitempty"`
}

type ProbeAck struct {
	OK      bool   `json:"ok"`
	Latency int    `json:"latency_ms"`
	Error   string `json:"error,omitempty"`
}

type Ping struct {
	TS int64 `json:"ts"`
	// ResourceWarning is set (even to "") on the periodic ping so the panel
	// can clear a stale watermark. A nil pointer omits the key. Apply-path
	// keepalive pings leave it nil and must not wipe the stored warning.
	ResourceWarning *string `json:"resource_warning,omitempty"`
}

// Logs is the agent's recent filtered journal, answered to pull_logs.
type Logs struct {
	Lines []string `json:"lines"`
}

type Pong struct {
	TS int64 `json:"ts"`
}

// Error is a server-initiated notification frame (not a req/resp ack).
// Code is a short machine-friendly identifier; Message is human-readable
// detail. Agents should log it; they should not assume the connection
// will close.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ConfigUpdate struct {
	PoolSize          int `json:"pool_size"`
	PanelLeaseSeconds int `json:"panel_lease_seconds,omitempty"`
}

// CellgwConfig is a panel → agent push of the node's cellular-gateway
// configuration. Config is the cellgw.NodeConfig JSON verbatim (the
// panel stores it per profile in settings; wsproto stays free of the
// cellgw package so old agents can ignore the frame). An empty Config
// with Enabled=false means "stop the gateway".
//
// CertPEM / KeyPEM carry the panel-issued (ACME) certificate pair when
// the profile's cert source is "acme" (v0.25.5). They travel ONLY on
// this authenticated agent channel — never in the stored config
// document, which the panel API echoes back to the browser. The agent
// writes them under its cellgw state dir (0600) and points the child's
// cert paths at the managed files. Empty for manual-cert configs.
type CellgwConfig struct {
	Enabled bool            `json:"enabled"`
	Config  json.RawMessage `json:"config,omitempty"`
	CertPEM string          `json:"cert_pem,omitempty"`
	KeyPEM  string          `json:"key_pem,omitempty"`
}

// CellgwPrecheck is a panel → agent one-shot request (v0.25.5): run
// the node-side half of the「启用前检查」against the config document in
// Config (the operator's current form state, not necessarily saved
// yet) — port conflicts, certificate files, exit reachability — and
// fold the result into the next cellgw_status report under "precheck".
type CellgwPrecheck struct {
	Config json.RawMessage `json:"config,omitempty"`
}

// CellgwRestore is a panel → agent one-shot command: the operator
// pressed "restore configured exit" on the node card after the probe
// state machine fell back to direct (design §4 — recovery is manual,
// never automatic). It carries no payload; the agent drops a control
// file into the cellgw child's work dir and the child consumes it.
type CellgwRestore struct{}

// CellgwStatus is an agent → panel notification carrying the gateway
// child's self-report (cellgw.Status JSON verbatim) plus the child's
// supervisor counters the agent itself owns.
type CellgwStatus struct {
	Running   bool            `json:"running"`
	Restarts  int             `json:"restarts"`
	LastError string          `json:"last_error,omitempty"`
	Status    json.RawMessage `json:"status,omitempty"`
}
