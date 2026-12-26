package nft

import (
	"context"
	"testing"

	"nft/internal/resolver"
)

func stubResolver(answers map[string][]string) *resolver.Resolver {
	return &resolver.Resolver{
		Lookup: func(ctx context.Context, host string) ([]string, error) {
			if a, ok := answers[host]; ok {
				return a, nil
			}
			return nil, resolver.ErrNoIPv4
		},
	}
}

// A guarded exit whose name flips from a public answer to a private one
// must lose its resolved IP (held back downstream), not be followed into
// the internal network (audit A2 rebinding).
func TestResolveHostsGuardRebindingFlip(t *testing.T) {
	r := stubResolver(map[string][]string{
		"flip.example": {"192.168.7.7"},
	})
	rules := []Rule{{Proto: "tcp", SrcPort: 80, DestHost: "flip.example", DestIP: "203.0.113.7", DestPort: 443, GuardExit: true}}
	out, changed, err := ResolveHosts(context.Background(), rules, r)
	if err == nil {
		t.Fatal("expected aggregated error for blocked answer")
	}
	if out[0].DestIP != "" {
		t.Fatalf("blocked flip must clear DestIP, got %q", out[0].DestIP)
	}
	if !changed {
		t.Fatal("expected changed=true when a live IP is revoked")
	}
}

// A mixed answer set (public first, private second) is refused whole.
func TestResolveHostsGuardMixedAnswers(t *testing.T) {
	r := stubResolver(map[string][]string{
		"mix.example": {"203.0.113.7", "10.0.0.1"},
	})
	rules := []Rule{{Proto: "tcp", SrcPort: 80, DestHost: "mix.example", DestPort: 443, GuardExit: true}}
	out, _, err := ResolveHosts(context.Background(), rules, r)
	if err == nil {
		t.Fatal("expected error for mixed answers")
	}
	if out[0].DestIP != "" {
		t.Fatalf("mixed answers must not resolve, got %q", out[0].DestIP)
	}
}

// The admin tier may resolve to a private address; the user tier may
// not; unguarded rules (inter-node relay hosts) are never policy-checked.
func TestResolveHostsGuardTiers(t *testing.T) {
	r := stubResolver(map[string][]string{
		"lan.example": {"192.168.1.5"},
	})
	admin := []Rule{{Proto: "tcp", SrcPort: 80, DestHost: "lan.example", DestPort: 443, GuardExit: true, AllowPrivate: true}}
	out, _, err := ResolveHosts(context.Background(), admin, r)
	if err != nil || out[0].DestIP != "192.168.1.5" {
		t.Fatalf("admin tier private resolve: out=%+v err=%v", out[0], err)
	}

	user := []Rule{{Proto: "tcp", SrcPort: 80, DestHost: "lan.example", DestPort: 443, GuardExit: true}}
	out, _, err = ResolveHosts(context.Background(), user, r)
	if err == nil || out[0].DestIP != "" {
		t.Fatalf("user tier private resolve must be refused: out=%+v err=%v", out[0], err)
	}

	relay := []Rule{{Proto: "tcp", SrcPort: 80, DestHost: "lan.example", DestPort: 443}}
	out, _, err = ResolveHosts(context.Background(), relay, r)
	if err != nil || out[0].DestIP != "192.168.1.5" {
		t.Fatalf("unguarded relay host must resolve unchecked: out=%+v err=%v", out[0], err)
	}
}

// Validate refuses a guarded literal target in a blocked segment, for
// both tiers where applicable — the apply-component backstop (A1).
func TestValidateGuardedLiteral(t *testing.T) {
	base := Rule{Proto: "tcp", SrcPort: 80, DestPort: 443, GuardExit: true}
	for _, ip := range []string{"127.0.0.1", "169.254.169.254", "0.0.0.0"} {
		r := base
		r.DestIP = ip
		if err := Validate(r); err == nil {
			t.Errorf("Validate(%s) must fail for every tier", ip)
		}
		r.AllowPrivate = true
		if err := Validate(r); err == nil {
			t.Errorf("Validate(%s) must fail even for admin tier", ip)
		}
	}
	r := base
	r.DestIP = "192.168.0.1"
	if err := Validate(r); err == nil {
		t.Error("user tier must refuse private literal")
	}
	r.AllowPrivate = true
	if err := Validate(r); err != nil {
		t.Errorf("admin tier must allow private literal: %v", err)
	}
	// Unguarded rules are not policy-checked.
	r = Rule{Proto: "tcp", SrcPort: 80, DestPort: 443, DestIP: "127.0.0.1"}
	if err := Validate(r); err != nil {
		t.Errorf("unguarded rule must not be policy-checked: %v", err)
	}
}
