package netguard

import (
	"context"
	"errors"
	"net"
	"testing"
)

// TestCheckIPMatrix is the hostile destination matrix: every reserved /
// private segment literal against both tiers. Public literals must pass
// both; private/CGNAT must pass admin only; loopback, link-local,
// metadata, multicast, unspecified and 0.0.0.0/8 must fail both.
func TestCheckIPMatrix(t *testing.T) {
	cases := []struct {
		ip      string
		userOK  bool
		adminOK bool
	}{
		// public — both tiers
		{"8.8.8.8", true, true},
		{"1.1.1.1", true, true},
		{"9.9.9.9", true, true},
		{"203.0.113.10", true, true}, // documentation range is routable-shaped; not blocked
		{"2606:4700:4700::1111", true, true},
		// loopback — neither
		{"127.0.0.1", false, false},
		{"127.1.2.3", false, false},
		{"::1", false, false},
		// metadata / link-local — neither
		{"169.254.169.254", false, false},
		{"169.254.1.1", false, false},
		{"fe80::1", false, false},
		// unspecified / this-host / broadcast / multicast — neither
		{"0.0.0.0", false, false},
		{"0.1.2.3", false, false},
		{"255.255.255.255", false, false},
		{"224.0.0.1", false, false},
		{"ff02::1", false, false},
		{"::", false, false},
		// private — admin only
		{"10.0.0.1", false, true},
		{"172.16.0.1", false, true},
		{"172.31.255.1", false, true},
		{"192.168.1.1", false, true},
		{"fc00::1", false, true},
		{"fd12:3456::1", false, true},
		// CGNAT — admin only
		{"100.64.0.1", false, true},
		{"100.127.255.1", false, true},
		// just outside CGNAT / private edges — public for both
		{"100.63.255.1", true, true},
		{"100.128.0.1", true, true},
		{"172.15.0.1", true, true},
		{"172.32.0.1", true, true},
	}
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Fatalf("bad test IP %q", c.ip)
		}
		if err := CheckIP(ip, TierUser); (err == nil) != c.userOK {
			t.Errorf("CheckIP(%s, TierUser) err=%v, want ok=%v", c.ip, err, c.userOK)
		}
		if err := CheckIP(ip, TierAdmin); (err == nil) != c.adminOK {
			t.Errorf("CheckIP(%s, TierAdmin) err=%v, want ok=%v", c.ip, err, c.adminOK)
		}
	}
}

func stubLookup(ips ...string) LookupFunc {
	return func(ctx context.Context, host string) ([]net.IP, error) {
		out := make([]net.IP, 0, len(ips))
		for _, s := range ips {
			out = append(out, net.ParseIP(s))
		}
		return out, nil
	}
}

// TestCheckHostRebindingShapes: a name answering with any blocked
// address is refused whole, even when a public answer comes first.
func TestCheckHostRebindingShapes(t *testing.T) {
	ctx := context.Background()

	if _, err := CheckHost(ctx, "good.example", TierUser, stubLookup("8.8.8.8", "1.1.1.1")); err != nil {
		t.Errorf("public-only answers should pass: %v", err)
	}
	if _, err := CheckHost(ctx, "evil.example", TierAdmin, stubLookup("8.8.8.8", "127.0.0.1")); err == nil {
		t.Errorf("mixed public+loopback answers must be refused even for admin")
	}
	if _, err := CheckHost(ctx, "evil.example", TierUser, stubLookup("8.8.8.8", "192.168.0.1")); err == nil {
		t.Errorf("mixed public+private answers must be refused for user tier")
	}
	if _, err := CheckHost(ctx, "lan.example", TierAdmin, stubLookup("192.168.0.1")); err != nil {
		t.Errorf("admin private-only answers should pass: %v", err)
	}
	// localhost by name resolves to loopback: refused for both tiers.
	if _, err := CheckHost(ctx, "localhost", TierAdmin, stubLookup("127.0.0.1")); err == nil {
		t.Errorf("localhost must be refused for admin too")
	}
}

// TestCheckHostFailClosed: resolution failure and empty answers are
// errors, never passes.
func TestCheckHostFailClosed(t *testing.T) {
	ctx := context.Background()
	fail := func(ctx context.Context, host string) ([]net.IP, error) {
		return nil, errors.New("no such host")
	}
	if _, err := CheckHost(ctx, "missing.example", TierUser, fail); err == nil {
		t.Errorf("unresolvable hostname must fail closed")
	}
	if _, err := CheckHost(ctx, "empty.example", TierUser, stubLookup()); err == nil {
		t.Errorf("empty answer must fail closed")
	}
	// Literal IPs never touch the lookup.
	if _, err := CheckHost(ctx, "127.0.0.1", TierUser, fail); err == nil {
		t.Errorf("literal loopback must be refused without lookup")
	}
	if ips, err := CheckHost(ctx, "8.8.4.4", TierUser, fail); err != nil || len(ips) != 1 {
		t.Errorf("literal public IP should pass without lookup: ips=%v err=%v", ips, err)
	}
}

func TestTierForRole(t *testing.T) {
	if TierForRole("admin") != TierAdmin {
		t.Error("admin role must map to TierAdmin")
	}
	for _, r := range []string{"user", "", "Admin", "operator"} {
		if TierForRole(r) != TierUser {
			t.Errorf("role %q must map to TierUser", r)
		}
	}
}
