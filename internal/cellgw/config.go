// Package cellgw is the cellular gateway data plane that runs on a kids
// entry node as a supervised child of nft-agent (design: kids集成5GPN蜂窝
// 网关-设计稿 v3). It terminates DNS-over-TLS with split-horizon answers
// (domestic → real IP, foreign → this node's public IP, ads → NXDOMAIN),
// then takes over the resulting TCP connections, recovers the intended
// target from TLS SNI / HTTP Host (or the recent-query association cache),
// and dials it out through a selectable exit (direct / chain / sing-box).
//
// The package is deliberately self-contained: it does not import the
// daemon or server packages, so the same code runs under the agent's
// supervisor and in tests.
package cellgw

import (
	"fmt"
	"net"
	"strings"
	"time"
)

// Exit kinds for ProfileConfig.ExitKind.
const (
	ExitDirect  = "direct"  // dial from this node
	ExitChain   = "chain"   // dial via a SOCKS5 endpoint that fronts a kids chain
	ExitSingBox = "singbox" // dial via the supervised sing-box outbound (loopback SOCKS5)
	// ExitRepo is a panel-side selection only: "use this landing-repo
	// entry as the exit". The server resolves it at save time into
	// ExitSingBox + a snapshot of the entry's share link (see
	// ExitRepoEntryID), so the agent never sees this kind — Validate
	// rejects it loudly if one slips through.
	ExitRepo = "repo"
)

// ProfileConfig is one gateway profile. Phase 1 only ever instantiates
// the "default" profile (self-use), but every structure is keyed by
// profile so a future multi-user phase is additive (design §8).
type ProfileConfig struct {
	Name string `json:"name"` // profile id, "default" in phase 1

	Enabled bool `json:"enabled"`

	// Domain is the gateway hostname (gw.example.com). It must have a
	// public A record pointing at this node — phones resolve the DoT
	// server name with ordinary DNS before they can connect.
	Domain string `json:"domain"`

	// GatewayIP is the public IPv4 foreign DNS answers point at, and the
	// address takeover connections land on. Empty = auto (the node's
	// declared relay host, filled in by the agent before launch).
	GatewayIP string `json:"gateway_ip"`

	// ClientCIDRs is the source whitelist (carrier NAT egress ranges).
	// Empty means the gateway refuses everyone (design §6: default deny).
	ClientCIDRs []string `json:"client_cidrs"`

	// ObserveOnly: serve DNS/takeover but only record source segments
	// (whitelist assistant) instead of enforcing ClientCIDRs.
	ObserveOnly bool `json:"observe_only"`

	AdsBlock bool `json:"ads_block"`

	// CustomDirect / CustomProxy are operator domain lists that win over
	// the built-in sets. Suffix match, case-insensitive, leading dot ok.
	CustomDirect []string `json:"custom_direct"`
	CustomProxy  []string `json:"custom_proxy"`

	// Upstreams. CNUpstreamDoH is a DNS-over-HTTPS URL used for domestic
	// names, always queried with ECS set to the client's /24.
	// ForeignUpstream is a host:port UDP resolver used to learn the real
	// addresses of foreign names (for takeover dialing and the geoip
	// second-stage check). It is queried directly by cellgw and never
	// flows back through this engine (loop prevention, design §2).
	// The Backup fields are second upstreams consulted only when the
	// primary fails (audit L3: a single upstream is a single point of
	// failure whose slow timeout used to stall every query 5–6s).
	CNUpstreamDoH         string `json:"cn_upstream_doh"`
	CNUpstreamDoHBackup   string `json:"cn_upstream_doh_backup,omitempty"`
	ForeignUpstream       string `json:"foreign_upstream"`
	ForeignUpstreamBackup string `json:"foreign_upstream_backup,omitempty"`

	// Abuse guards (audit L1). QueryRatePerSec/QueryBurst bound the
	// per-source DoT query rate (token bucket); MaxTakeoverConns caps
	// concurrent taken-over connections globally and MaxConnsPerSource
	// per client IP. Defaults are deliberately generous — they exist to
	// stop a runaway app or a segment neighbour from exhausting the
	// child, not to shape normal phone traffic.
	QueryRatePerSec   int `json:"query_rate_per_sec"`   // default 50
	QueryBurst        int `json:"query_burst"`          // default 100
	MaxTakeoverConns  int `json:"max_takeover_conns"`   // default 512
	MaxConnsPerSource int `json:"max_conns_per_source"` // default 64

	ExitKind string `json:"exit_kind"`
	// ExitChainAddr is the SOCKS5 host:port for ExitChain.
	ExitChainAddr string `json:"exit_chain_addr,omitempty"`
	// ExitNodeLink is a share link (ss://, vless://, ...) for ExitSingBox.
	ExitNodeLink string `json:"exit_node_link,omitempty"`
	// ExitRepoEntryID / ExitRepoEntryName record the landing-repo entry
	// the admin picked when saving with ExitKind="repo". The server
	// snapshots the entry's current share link into ExitNodeLink at
	// save time and rewrites the kind to ExitSingBox; later edits to
	// the repo entry do NOT propagate until the config is saved again
	// (snapshot semantics, stated on the panel card).
	ExitRepoEntryID   int64  `json:"exit_repo_entry_id,omitempty"`
	ExitRepoEntryName string `json:"exit_repo_entry_name,omitempty"`

	// Cloudflare sync state for the gateway Domain (server-managed;
	// the agent ignores these). Written by the panel's "从 Cloudflare
	// 选择" action after a successful A-record upsert through the same
	// CF token the landing repo uses. CFRecordIP / CFRecordSyncedAt are
	// what the card shows as 同步状态; they are only ever written after
	// the CF API confirmed the record — never optimistically.
	CFZoneID         string `json:"cf_zone_id,omitempty"`
	CFZoneName       string `json:"cf_zone_name,omitempty"`
	CFRecordIP       string `json:"cf_record_ip,omitempty"`
	CFRecordSyncedAt int64  `json:"cf_record_synced_at,omitempty"`

	// Listen addresses. DoTAddr is the DNS-over-TLS listener (default
	// :853). PlainDNSAddr optionally serves unencrypted DNS (tests and
	// trusted LANs only; empty disables). TakeoverAddr is where nftables
	// REDIRECT lands taken-over TCP (default 127.0.0.1:15001 — REDIRECT
	// rewrites the destination to the local address, so loopback bind
	// is correct and keeps the listener off the public interface).
	DoTAddr      string `json:"dot_addr"`
	PlainDNSAddr string `json:"plain_dns_addr,omitempty"`
	TakeoverAddr string `json:"takeover_addr"`

	// TLS cert/key for the DoT listener (and DoH if enabled later).
	// Managed by the cert manager; hot-reloaded on change.
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`

	// ProbeURL is fetched through the active exit every ProbeInterval;
	// ProbeFailures consecutive failures fall back to direct exit.
	ProbeURL      string `json:"probe_url"`
	ProbeInterval int    `json:"probe_interval_sec"` // default 60
	ProbeFailures int    `json:"probe_failures"`     // default 3

	// AssocWindowSec is the recent-foreign-query association window.
	AssocWindowSec int `json:"assoc_window_sec"` // default 120

	// MemLimitMB caps the child process RSS (supervisor watchdog).
	MemLimitMB int `json:"mem_limit_mb"` // default 256
}

// NodeConfig is the on-disk / on-wire configuration of one cellgw child:
// the machine-level bits plus the profile set.
type NodeConfig struct {
	Profiles []ProfileConfig `json:"profiles"`
	// RulesetVersion is echoed in status so the panel can show which
	// geosite/ads snapshot the agent is running.
	RulesetVersion string `json:"ruleset_version,omitempty"`
	// SingBoxPath overrides the sing-box binary lookup ("" = PATH).
	// The daemon's distributor fills this with the managed binary's
	// path when it is empty (see SingBoxVersion).
	SingBoxPath string `json:"singbox_path,omitempty"`
	// SingBoxVersion is the sing-box release the agent's distributor
	// should install from the official SagerNet releases
	// ("" = DefaultSingBoxVersion). SingBoxSHA256 optionally pins the
	// release archive's sha256; when set it must agree with the
	// digest GitHub publishes for the asset.
	SingBoxVersion string `json:"singbox_version,omitempty"`
	SingBoxSHA256  string `json:"singbox_sha256,omitempty"`
	// WorkDir holds generated files (sing-box config, status file).
	WorkDir string `json:"work_dir,omitempty"`
}

// DefaultProfile returns the phase-1 self-use profile with sane defaults.
func DefaultProfile() ProfileConfig {
	return ProfileConfig{
		Name:            "default",
		AdsBlock:        true,
		CNUpstreamDoH:   "https://dns.alidns.com/dns-query",
		ForeignUpstream: "8.8.8.8:53",
		// Backup upstreams (different operators, so one provider's
		// outage does not take both down).
		CNUpstreamDoHBackup:   "https://doh.pub/dns-query",
		ForeignUpstreamBackup: "1.1.1.1:53",
		QueryRatePerSec:       50,
		QueryBurst:            100,
		MaxTakeoverConns:      512,
		MaxConnsPerSource:     64,
		ExitKind:              ExitDirect,
		DoTAddr:               ":853",
		TakeoverAddr:          "127.0.0.1:15001",
		ProbeURL:              "https://www.gstatic.com/generate_204",
		ProbeInterval:         60,
		ProbeFailures:         3,
		AssocWindowSec:        120,
		MemLimitMB:            256,
	}
}

// Profile returns the named profile (phase 1: "default").
func (c *NodeConfig) Profile(name string) (ProfileConfig, bool) {
	for _, p := range c.Profiles {
		if p.Name == name {
			return p, true
		}
	}
	return ProfileConfig{}, false
}

// withDefaults fills zero fields from DefaultProfile.
func (p *ProfileConfig) withDefaults() {
	d := DefaultProfile()
	if p.Name == "" {
		p.Name = d.Name
	}
	if p.CNUpstreamDoH == "" {
		p.CNUpstreamDoH = d.CNUpstreamDoH
	}
	if p.CNUpstreamDoHBackup == "" {
		p.CNUpstreamDoHBackup = d.CNUpstreamDoHBackup
	}
	if p.ForeignUpstream == "" {
		p.ForeignUpstream = d.ForeignUpstream
	}
	if p.ForeignUpstreamBackup == "" {
		p.ForeignUpstreamBackup = d.ForeignUpstreamBackup
	}
	if p.QueryRatePerSec <= 0 {
		p.QueryRatePerSec = d.QueryRatePerSec
	}
	if p.QueryBurst <= 0 {
		p.QueryBurst = d.QueryBurst
	}
	if p.MaxTakeoverConns <= 0 {
		p.MaxTakeoverConns = d.MaxTakeoverConns
	}
	if p.MaxConnsPerSource <= 0 {
		p.MaxConnsPerSource = d.MaxConnsPerSource
	}
	if p.ExitKind == "" {
		p.ExitKind = d.ExitKind
	}
	if p.DoTAddr == "" {
		p.DoTAddr = d.DoTAddr
	}
	if p.TakeoverAddr == "" {
		p.TakeoverAddr = d.TakeoverAddr
	}
	if p.ProbeURL == "" {
		p.ProbeURL = d.ProbeURL
	}
	if p.ProbeInterval <= 0 {
		p.ProbeInterval = d.ProbeInterval
	}
	if p.ProbeFailures <= 0 {
		p.ProbeFailures = d.ProbeFailures
	}
	if p.AssocWindowSec <= 0 {
		p.AssocWindowSec = d.AssocWindowSec
	}
	if p.MemLimitMB <= 0 {
		p.MemLimitMB = d.MemLimitMB
	}
}

// Validate checks a profile for launch-blocking problems. It returns the
// first error found; callers surface it verbatim (no silent failure).
func (p ProfileConfig) Validate() error {
	p.withDefaults()
	if p.Domain == "" {
		return fmt.Errorf("cellgw: gateway domain is empty (a public A record for it must point at this node)")
	}
	if strings.Contains(p.Domain, "://") || strings.ContainsAny(p.Domain, "/ ") {
		return fmt.Errorf("cellgw: gateway domain %q is not a bare hostname", p.Domain)
	}
	if p.GatewayIP != "" {
		ip := net.ParseIP(p.GatewayIP)
		if ip == nil || ip.To4() == nil {
			return fmt.Errorf("cellgw: gateway_ip %q is not an IPv4 address", p.GatewayIP)
		}
	}
	for _, c := range p.ClientCIDRs {
		if _, _, err := net.ParseCIDR(c); err != nil {
			return fmt.Errorf("cellgw: client_cidr %q: %v", c, err)
		}
	}
	if p.Enabled && !p.ObserveOnly && len(p.ClientCIDRs) == 0 {
		return fmt.Errorf("cellgw: enabled with an empty client whitelist would refuse everyone; add carrier NAT ranges or set observe_only")
	}
	switch p.ExitKind {
	case ExitDirect:
	case ExitChain:
		if p.ExitChainAddr == "" {
			return fmt.Errorf("cellgw: exit_kind=chain needs exit_chain_addr (SOCKS5 host:port)")
		}
	case ExitSingBox:
		if p.ExitNodeLink == "" {
			return fmt.Errorf("cellgw: exit_kind=singbox needs exit_node_link")
		}
	case ExitRepo:
		// Panel-side selection only — the server resolves it to
		// singbox + snapshot link before anything is stored or pushed.
		return fmt.Errorf("cellgw: exit_kind=repo must be resolved by the server before dispatch")
	default:
		return fmt.Errorf("cellgw: unknown exit_kind %q", p.ExitKind)
	}
	if p.CertFile == "" || p.KeyFile == "" {
		return fmt.Errorf("cellgw: cert_file/key_file are required for the DoT listener")
	}
	return nil
}

// ProbeIntervalDur / assocWindow are the duration views of the int fields.
func (p ProfileConfig) ProbeIntervalDur() time.Duration {
	if p.ProbeInterval <= 0 {
		return 60 * time.Second
	}
	return time.Duration(p.ProbeInterval) * time.Second
}

func (p ProfileConfig) assocWindow() time.Duration {
	if p.AssocWindowSec <= 0 {
		return 120 * time.Second
	}
	return time.Duration(p.AssocWindowSec) * time.Second
}
