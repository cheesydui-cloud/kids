package daemon

// AgentMeta holds the dialer's persisted runtime state — bookkeeping
// the daemon needs across restarts to short-circuit redundant
// apply_ruleset pushes after reconnect.
type AgentMeta struct {
	// LastAppliedRev is the panel-segment version identifier the daemon
	// has most recently acknowledged. Reported in hello so the server
	// can skip pushing an apply_ruleset whose contents the daemon already
	// has on disk.
	LastAppliedRev string `json:"last_applied_rev,omitempty"`

	// PanelURL is purely diagnostic. The authoritative connect target
	// is the --connect flag in the systemd unit; this field is written
	// for ops visibility when reading state.json by hand.
	PanelURL string `json:"panel_url,omitempty"`

	// HopKeys maps "proto/port" to the hop identity of the ruleset that is
	// currently applied. A sample taken before a flush must use the map
	// from before that flush; the map is replaced only after the flush
	// succeeds. Empty values are not identities and are not stored.
	HopKeys map[string]string `json:"hop_keys,omitempty"`
}
