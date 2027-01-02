package server

import (
	"testing"
	"time"

	"nft/internal/db"
)

func TestGeoResolverIPLiteralHosts(t *testing.T) {
	g := &geoResolver{cache: map[string]geoCacheEntry{}}
	cases := map[string]string{
		"133.11.1.1":     "JP",
		"8.8.8.8":        "US",
		"8.8.8.8:53":     "US", // host:port is stripped
		"[2001::1]:443":  "US",
		"10.0.0.1":       "",
		"203.0.113.5":    "",
		"":               "",
		"  217.6.100.1 ": "DE",
	}
	for in, want := range cases {
		if got := g.countryForHost(in); got != want {
			t.Errorf("countryForHost(%q) = %q, want %q", in, got, want)
		}
	}
	// Second pass must come from cache and agree.
	if got := g.countryForHost("133.11.1.1"); got != "JP" {
		t.Errorf("cached lookup = %q, want JP", got)
	}
}

func TestGeoResolverNodePreference(t *testing.T) {
	g := &geoResolver{cache: map[string]geoCacheEntry{}}
	n := &db.Node{RelayHost: "133.11.1.1", RelayHostV6: "2001::1", Address: "8.8.8.8"}
	if got := g.countryForNode(n); got != "JP" {
		t.Errorf("relay host wins: got %q, want JP", got)
	}
	n2 := &db.Node{RelayHost: "", Address: "8.8.8.8"}
	if got := g.countryForNode(n2); got != "US" {
		t.Errorf("address fallback: got %q, want US", got)
	}
	if got := g.countryForNode(nil); got != "" {
		t.Errorf("nil node: got %q, want empty", got)
	}
	if got := g.countryForNode(&db.Node{}); got != "" {
		t.Errorf("empty node: got %q, want empty", got)
	}
}

func TestGeoResolverNodeEgressPreference(t *testing.T) {
	g := &geoResolver{cache: map[string]geoCacheEntry{}}
	// Dual-IP node (NNB Shanghai–Japan IX shape): entry in CN, the agent's
	// probed egress in JP. Since v0.26.6 the topology flag follows the
	// egress — that is where the node's traffic (and the segment probes)
	// actually leave from.
	n := &db.Node{RelayHost: "114.111.176.37", EgressIPProbed: "133.18.42.107"}
	if got := g.countryForNode(n); got != "JP" {
		t.Errorf("probed egress wins over entry: got %q, want JP", got)
	}
	// A manual egress override beats the probed value.
	n.EgressIP = "8.8.8.8"
	if got := g.countryForNode(n); got != "US" {
		t.Errorf("manual egress wins over probed: got %q, want US", got)
	}
	// An egress with no table coverage falls back to the entry address.
	n.EgressIP = "203.0.113.5"
	n.EgressIPProbed = ""
	if got := g.countryForNode(n); got != "CN" {
		t.Errorf("uncovered egress falls back to entry: got %q, want CN", got)
	}
	// No egress at all keeps the pre-v0.26.6 entry behaviour.
	n.EgressIP = ""
	if got := g.countryForNode(n); got != "CN" {
		t.Errorf("no egress falls back to entry: got %q, want CN", got)
	}
}

func TestHostOnly(t *testing.T) {
	cases := map[string]string{
		"1.2.3.4":       "1.2.3.4",
		"1.2.3.4:8080":  "1.2.3.4",
		"[2001::5]:443": "2001::5",
		"[2001::5]":     "2001::5",
		"example.com":   "example.com",
		"":              "",
	}
	for in, want := range cases {
		if got := hostOnly(in); got != want {
			t.Errorf("hostOnly(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRuleRateWindow(t *testing.T) {
	w := newRuleRateWindow()
	t0 := time.Unix(1_700_000_000, 0)
	w.add(7, 100, t0)
	w.add(7, 50, t0.Add(4*time.Second)) // same 5s bucket
	w.add(7, 25, t0.Add(6*time.Second)) // next bucket
	w.add(8, 999, t0)                   // different rule
	w.add(0, 500, t0)                   // invalid rule id ignored
	w.add(7, 0, t0)                     // zero bytes ignored
	if got := w.recentBytes(7, t0.Add(6*time.Second)); got != 175 {
		t.Fatalf("recentBytes = %d, want 175", got)
	}
	if got := w.recentBytes(8, t0); got != 999 {
		t.Fatalf("rule 8 recentBytes = %d, want 999", got)
	}
	// Exactly at the window edge the oldest bucket (epoch e-59) still
	// counts; one bucket later it has fully expired.
	edge := t0.Add(time.Duration(rateBucketCount-1) * rateBucketSecs * time.Second)
	if got := w.recentBytes(7, edge); got != 175 {
		t.Fatalf("at window edge = %d, want 175", got)
	}
	after := t0.Add(time.Duration(rateBucketCount+1) * rateBucketSecs * time.Second)
	if got := w.recentBytes(7, after); got != 0 {
		t.Fatalf("after window = %d, want 0", got)
	}
	// A nil window is a safe no-op (Hubs built literally in tests).
	var nilWin *ruleRateWindow
	nilWin.add(1, 10, t0)
	if got := nilWin.recentBytes(1, t0); got != 0 {
		t.Fatalf("nil window = %d, want 0", got)
	}
}

func TestRecordSpeedFeedsRateWindowFromEntryHopOnly(t *testing.T) {
	h := NewHub(nil)
	hopMap := map[string]*db.RuleHop{
		"tcp/30001": {RuleID: 42, Position: 0, HopKey: "k-entry"},
		"tcp/30002": {RuleID: 42, Position: 1, HopKey: "k-transit"},
	}
	samples := []accountedSample{
		{proto: "tcp", port: 30001, hopKey: "k-entry", sumUp: 600, sumDown: 400},
		{proto: "tcp", port: 30002, hopKey: "k-transit", sumUp: 600, sumDown: 400},
	}
	h.recordSpeed(11, samples, hopMap, nil)
	if got := h.RuleRecentBytes(42); got != 1000 {
		t.Fatalf("RuleRecentBytes = %d, want 1000 (entry hop only, not hop-summed 2000)", got)
	}
}

func TestGeoResolverNodeEgressObserved(t *testing.T) {
	g := &geoResolver{cache: map[string]geoCacheEntry{}}
	// NAT shape: private self-probe must not steer the flag; the public
	// panel-observed source (JP) is the node's egress country.
	n := &db.Node{RelayHost: "114.111.176.37", EgressIPProbed: "172.16.2.29", EgressIPObserved: "133.18.42.107"}
	if got := g.countryForNode(n); got != "JP" {
		t.Errorf("observed egress country: got %q, want JP", got)
	}
	// No observed value: private probed is skipped, entry country wins.
	n.EgressIPObserved = ""
	if got := g.countryForNode(n); got != "CN" {
		t.Errorf("private probed skipped to entry: got %q, want CN", got)
	}
	// A private observed value is skipped the same way.
	n.EgressIPObserved = "10.0.0.9"
	if got := g.countryForNode(n); got != "CN" {
		t.Errorf("private observed skipped to entry: got %q, want CN", got)
	}
}
