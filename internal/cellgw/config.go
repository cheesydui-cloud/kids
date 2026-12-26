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
	"net/url"
	"sort"
	"strings"
	"time"
)

// Certificate sources for ProfileConfig.CertSource.
const (
	// CertSourceManual: the operator places cert/key files on the node
	// and fills CertFile/KeyFile with their paths (the original mode).
	CertSourceManual = "manual"
	// CertSourceACME: the panel issues a Let's Encrypt certificate via
	// ACME DNS-01 (Cloudflare) and delivers the PEM pair to the agent
	// over the config channel; the agent writes it under its cellgw
	// state dir and CertFile/KeyFile are rewritten to those managed
	// paths by the daemon before the child starts.
	CertSourceACME = "acme"
)

// ACME issuance states stored on the profile (server-managed).
const (
	ACMEStateIssuing = "issuing" // an issuance attempt is running
	ACMEStateReady   = "ready"   // a usable certificate is stored + delivered
	ACMEStateFailed  = "failed"  // last attempt failed; ACMEError says why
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

	// GatewayIPSource / GatewayIPSourceHost are server-managed and
	// only travel on PUSHED copies of this document (formal config and
	// precheck probes): the stored document keeps GatewayIP empty
	// (auto), and before a push the server fills the effective IPv4
	// from its full source set (see server resolveCellgwGatewayIP) and
	// stamps where it came from — "manual" (hand-filled in this
	// document), "node" (an IPv4 the node reported: relay-host literal
	// or BackendIP) or "resolved" (the relay domain was DNS-resolved;
	// GatewayIPSourceHost then holds that domain). The agent echoes
	// them back in its precheck report so the panel can reconcile the
	// exact document the child will run (v0.25.6: until then the push
	// paths never filled GatewayIP, and an agent whose only source —
	// its --relay-host flag — could not yield the IP ran with an
	// empty one even though the server had it in BackendIP).
	GatewayIPSource     string `json:"gateway_ip_source,omitempty"`
	GatewayIPSourceHost string `json:"gateway_ip_source_host,omitempty"`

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
	// CFRecordIPSource says where the synced A-record value came from:
	// "manual" (the profile's hand-filled GatewayIP), "node" (an IPv4
	// the node itself reported) or "resolved" (the node's relay domain
	// was DNS-resolved; CFRecordIPHost then holds that domain). The
	// card shows it so the operator can tell a typed IP from a derived
	// one (v0.25.3: relay hosts are domains by design, and silently
	// treating them as IPs caused real save/sync failures).
	CFRecordIPSource string `json:"cf_record_ip_source,omitempty"`
	CFRecordIPHost   string `json:"cf_record_ip_host,omitempty"`

	// CertSource selects where the DoT certificate comes from:
	// "" / CertSourceManual = operator-placed files at CertFile /
	// KeyFile; CertSourceACME = panel-issued (ACME DNS-01) and
	// delivered to the agent, which rewrites CertFile/KeyFile to the
	// managed paths under its state dir.
	CertSource string `json:"cert_source,omitempty"`

	// ACME issuance state (server-managed; the agent ignores these).
	// ACMEState is "", "issuing", "ready" or "failed". The PEM pair
	// itself is NOT stored in this document (it is echoed back to the
	// panel card) — it lives in dedicated settings keys and travels to
	// the agent inside the wsproto.CellgwConfig frame only.
	ACMEState        string `json:"acme_state,omitempty"`
	ACMEError        string `json:"acme_error,omitempty"`
	ACMEIssuedAt     int64  `json:"acme_issued_at,omitempty"`
	ACMECertNotAfter int64  `json:"acme_cert_not_after,omitempty"`
	ACMEFingerprint  string `json:"acme_fingerprint,omitempty"`

	// ProtectedPorts lists destination ports on the gateway IP that
	// the takeover REDIRECT must NEVER swallow: the node's own
	// services (SSH above all). nil = unset → DefaultProtectedPorts
	// (just 22). A non-nil list REPLACES the default wholesale — so a
	// list without 22 leaves SSH exposed to the takeover, which is
	// why the panel precheck shouts about exactly that case
	// (v0.25.12: until this field existed the redirect excluded only
	// the DoT and takeover ports, so SSH to the gateway IP was
	// redirected into the proxy; sshd speaks first, the proxy waits
	// for a client first byte, and the connection died before the
	// handshake — the operator was locked out of his own node).
	// The DoT and takeover ports are always excluded on top of this
	// list; they are not the operator's to un-protect.
	ProtectedPorts []int `json:"protected_ports,omitempty"`

	// Listen addresses. DoTAddr is the DNS-over-TLS listener (default
	// :853). PlainDNSAddr optionally serves unencrypted DNS (tests and
	// trusted LANs only; empty disables). TakeoverAddr is where nftables
	// REDIRECT lands taken-over TCP (default 0.0.0.0:15001). It MUST be
	// a wildcard bind: REDIRECT rewrites the destination to the
	// INCOMING INTERFACE's primary address (e.g. the node's public IP),
	// not to 127.0.0.1 — the pre-v0.25.9 default of 127.0.0.1:15001
	// left redirected packets with no socket to land on, so the kernel
	// reset them and the takeover never saw a single connection on a
	// real node (the drill never exercised a real nft REDIRECT path).
	// The wildcard bind is not an exposure: the input chain accepts
	// the takeover port only for connections the prerouting chain
	// ct-marked as redirected (plus loopback) and drops every direct
	// external hit, and the proxy re-checks the source whitelist
	// itself (audit S2/M5).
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
		TakeoverAddr:          "0.0.0.0:15001",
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
	// v0.25.9 self-heal for stored configs: every profile saved before
	// this version carries the old loopback takeover address (it was
	// the shipped default, in the Go defaults and in the panel form),
	// and a loopback-bound takeover listener can never receive a
	// REDIRECTed connection (see the TakeoverAddr field comment).
	// There is no legitimate loopback takeover configuration — the
	// redirect path never targets loopback — so rewrite any loopback
	// host to the wildcard on the same port instead of leaving
	// upgraded nodes silently broken until someone re-saves.
	if host, port, err := net.SplitHostPort(p.TakeoverAddr); err == nil {
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			p.TakeoverAddr = net.JoinHostPort("0.0.0.0", port)
		}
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

// Normalize trims surrounding whitespace from every free-text field
// (and from list entries). Pasted values routinely carry leading or
// trailing spaces; before v0.25.3 a single leading space in the
// gateway domain made the whole save fail validation. The server
// calls this on every save, the child inherits clean values.
// ApplyDefaults fills defaults and applies the self-heals
// (including the v0.25.9 loopback takeover rewrite) on every profile
// in place. Exported for the agent's write path: until v0.25.10 the
// agent wrote the panel's document to disk verbatim and only the
// child's own in-memory copies were healed, so the config.json on
// the node permanently showed the broken loopback takeover address
// — misleading anyone (or any future consumer that forgets to heal)
// reading the file that actually drives the child.
func (c *NodeConfig) ApplyDefaults() {
	for i := range c.Profiles {
		c.Profiles[i].withDefaults()
	}
}

func (p *ProfileConfig) Normalize() {
	p.Name = strings.TrimSpace(p.Name)
	p.Domain = strings.TrimSpace(p.Domain)
	p.GatewayIP = strings.TrimSpace(p.GatewayIP)
	p.GatewayIPSource = strings.TrimSpace(p.GatewayIPSource)
	p.GatewayIPSourceHost = strings.TrimSpace(p.GatewayIPSourceHost)
	p.CNUpstreamDoH = strings.TrimSpace(p.CNUpstreamDoH)
	p.CNUpstreamDoHBackup = strings.TrimSpace(p.CNUpstreamDoHBackup)
	p.ForeignUpstream = strings.TrimSpace(p.ForeignUpstream)
	p.ForeignUpstreamBackup = strings.TrimSpace(p.ForeignUpstreamBackup)
	p.ExitChainAddr = strings.TrimSpace(p.ExitChainAddr)
	p.ExitNodeLink = strings.TrimSpace(p.ExitNodeLink)
	p.ExitRepoEntryName = strings.TrimSpace(p.ExitRepoEntryName)
	p.DoTAddr = strings.TrimSpace(p.DoTAddr)
	p.PlainDNSAddr = strings.TrimSpace(p.PlainDNSAddr)
	p.TakeoverAddr = strings.TrimSpace(p.TakeoverAddr)
	p.CertFile = strings.TrimSpace(p.CertFile)
	p.KeyFile = strings.TrimSpace(p.KeyFile)
	p.CertSource = strings.TrimSpace(p.CertSource)
	p.ProbeURL = strings.TrimSpace(p.ProbeURL)
	trimList := func(in []string) []string {
		out := in[:0]
		for _, s := range in {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	p.ClientCIDRs = trimList(p.ClientCIDRs)
	p.CustomDirect = trimList(p.CustomDirect)
	p.CustomProxy = trimList(p.CustomProxy)
}

// SSHPort is the one port whose takeover is an operator lockout,
// named once so the renderer, the precheck and the tests agree.
const SSHPort = 22

// DefaultProtectedPorts is the protected set for a profile whose
// ProtectedPorts was never set: SSH only. The agent process itself
// has no public TCP listener to protect (its panel channel is an
// outbound websocket, its local control socket is a unix socket), so
// 22 is the one deterministic node service port.
var DefaultProtectedPorts = []int{SSHPort}

// EffectiveProtectedPorts returns the operator's protected set with
// the nil-means-default rule applied, deduplicated and sorted (the
// renderer needs a deterministic order for snapshot tests). The
// result never includes the DoT/takeover ports — those are excluded
// separately and unconditionally.
func (p ProfileConfig) EffectiveProtectedPorts() []int {
	src := p.ProtectedPorts
	if src == nil {
		src = DefaultProtectedPorts
	}
	seen := map[int]bool{}
	out := make([]int, 0, len(src))
	for _, n := range src {
		if n <= 0 || n > 65535 || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// CertSourceOrDefault returns the effective certificate source:
// anything that is not CertSourceACME behaves as manual (the historic
// default), so old stored configs keep working untouched.
func (p ProfileConfig) CertSourceOrDefault() string {
	if p.CertSource == CertSourceACME {
		return CertSourceACME
	}
	return CertSourceManual
}

// Validate checks a profile for launch-blocking problems, INCLUDING
// the certificate requirement. The child calls it at startup; the
// panel calls it (indirectly, via its own enable gate) when enabling.
// Saving a config must NOT use this — use ValidateForSave, so a config
// can be stored before its certificate exists (v0.25.5 split: until
// then, saving demanded cert paths that could not exist yet because
// ACME was only a stub — the user was walled at the save button).
func (p ProfileConfig) Validate() error {
	if err := p.ValidateForSave(); err != nil {
		return err
	}
	if p.CertFile == "" || p.KeyFile == "" {
		if p.CertSourceOrDefault() == CertSourceACME {
			return fmt.Errorf("证书来源是自动签发，但本机还没收到面板下发的证书文件：请等面板签发完成并下发到节点后再启动，或改用手工证书")
		}
		return fmt.Errorf("证书或私钥文件路径没有填：DoT 监听必须有证书，请在「高级设置」里填节点本地的证书与私钥文件路径")
	}
	return nil
}

// ValidateForSave checks everything Validate does EXCEPT the
// certificate requirement. It returns the first error found; callers
// surface it verbatim (no silent failure), so messages are written
// for the operator, in Chinese: they say which field is wrong and
// what it should look like. (Until v0.25.3 these were English
// internals like "gateway_ip %q is not an IPv4 address", which the
// panel showed to the admin as-is.)
func (p ProfileConfig) ValidateForSave() error {
	p.withDefaults()
	if p.Domain == "" {
		return fmt.Errorf("网关域名没有填：请填一个域名（如 gw.example.com），并确认它的 A 记录指向本节点")
	}
	if strings.Contains(p.Domain, "://") || strings.ContainsAny(p.Domain, "/ ") ||
		strings.Contains(p.Domain, ":") || !strings.Contains(p.Domain, ".") {
		return fmt.Errorf("网关域名 %q 格式不对：只填纯域名（如 gw.example.com），不要带 https://、路径、端口或空格", p.Domain)
	}
	if p.GatewayIP != "" {
		ip := net.ParseIP(p.GatewayIP)
		if ip == nil || ip.To4() == nil {
			return fmt.Errorf("网关公网 IP %q 不是 IPv4 地址：请填数字形式的 IP（如 203.0.113.10），或留空让系统自动使用节点地址", p.GatewayIP)
		}
	}
	for _, c := range p.ClientCIDRs {
		_, ipnet, err := net.ParseCIDR(c)
		if err != nil {
			return fmt.Errorf("来源白名单 %q 不是合法的网段：请按 CIDR 格式填写，如 203.0.113.0/24", c)
		}
		// Audit D1: IPv6 CIDRs could be saved but never matched
		// (CIDRSet is IPv4-only) and, worse, were spliced verbatim
		// into the nft `ip saddr` set, failing the WHOLE table
		// apply. Reject them at save time with the reason.
		if ipnet.IP.To4() == nil {
			return fmt.Errorf("来源白名单 %q 是 IPv6 网段：本网关只支持 IPv4（手机侧走 IPv4 接管），请改填 IPv4 网段", c)
		}
	}
	for _, n := range p.ProtectedPorts {
		if n <= 0 || n > 65535 {
			return fmt.Errorf("接管排除端口 %d 不合法：端口必须是 1–65535 之间的数字", n)
		}
	}
	if p.Enabled && !p.ObserveOnly && len(p.ClientCIDRs) == 0 {
		return fmt.Errorf("网关已启用但来源白名单是空的，这样谁都连不上：请填写运营商 NAT 网段（如 223.104.0.0/16），或先开启观察模式")
	}
	if u, err := url.Parse(p.CNUpstreamDoH); err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("国内上游 DoH %q 格式不对：应为 https:// 开头的 DoH 地址，如 https://dns.alidns.com/dns-query", p.CNUpstreamDoH)
	}
	if p.CNUpstreamDoHBackup != "" {
		if u, err := url.Parse(p.CNUpstreamDoHBackup); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("备用国内上游 DoH %q 格式不对：应为 https:// 开头的 DoH 地址，如 https://doh.pub/dns-query", p.CNUpstreamDoHBackup)
		}
	}
	// ProbeURL (audit A6): must be https with a public host. The
	// child fetches it through the exit every probe interval; an
	// unvalidated URL let a config point the prober at internal
	// http services. A literal blocked IP is refused here; hostnames
	// are re-checked at probe time in probeThrough.
	if p.ProbeURL != "" {
		u, err := url.Parse(p.ProbeURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("探活地址 %q 格式不对：应为 https:// 开头的地址，如 https://www.gstatic.com/generate_204", p.ProbeURL)
		}
		if ip := net.ParseIP(u.Hostname()); ip != nil && IsBlockedTargetIP(ip) {
			return fmt.Errorf("探活地址 %q 指向禁止的地址段（回环/内网/元数据等），已拒绝", p.ProbeURL)
		}
	}
	if !validHostPort(p.ForeignUpstream) {
		return fmt.Errorf("国外上游 DNS %q 格式不对：应为 host:port，如 8.8.8.8:53", p.ForeignUpstream)
	}
	if p.ForeignUpstreamBackup != "" && !validHostPort(p.ForeignUpstreamBackup) {
		return fmt.Errorf("备用国外上游 DNS %q 格式不对：应为 host:port，如 1.1.1.1:53", p.ForeignUpstreamBackup)
	}
	switch p.ExitKind {
	case ExitDirect:
	case ExitChain:
		if p.ExitChainAddr == "" {
			return fmt.Errorf("出口选择了「中转链」，但没有填 SOCKS5 入口地址（格式 host:port，如 127.0.0.1:11080）")
		}
		if !validHostPort(p.ExitChainAddr) {
			return fmt.Errorf("中转链 SOCKS5 地址 %q 格式不对：应为 host:port，如 127.0.0.1:11080", p.ExitChainAddr)
		}
	case ExitSingBox:
		if p.ExitNodeLink == "" {
			return fmt.Errorf("出口选择了「节点链接」，但链接没有填")
		}
	case ExitRepo:
		// Panel-side selection only — the server resolves it to
		// singbox + snapshot link before anything is stored or pushed.
		return fmt.Errorf("出口「落地仓库」还没有在服务端解析成链接（内部状态异常），请重新保存一次配置")
	default:
		return fmt.Errorf("出口类型 %q 不认识，请重新选择出口", p.ExitKind)
	}
	return nil
}

// validHostPort reports whether s is host:port with a numeric port.
func validHostPort(s string) bool {
	_, port, err := net.SplitHostPort(s)
	if err != nil || port == "" {
		return false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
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
