package daemon

import (
	"testing"

	"nft/internal/nft"
)

// partitionGuarded holds back only guarded rules whose resolved target
// is blocked for their tier; everything else flows through.
func TestPartitionGuarded(t *testing.T) {
	rules := []nft.Rule{
		{Proto: "tcp", SrcPort: 10001, DestIP: "203.0.113.7", DestPort: 443, GuardExit: true},                        // public user exit: ok
		{Proto: "tcp", SrcPort: 10002, DestIP: "127.0.0.1", DestPort: 22, GuardExit: true},                           // loopback: blocked
		{Proto: "tcp", SrcPort: 10003, DestIP: "169.254.169.254", DestPort: 80, GuardExit: true, AllowPrivate: true}, // metadata: blocked even admin
		{Proto: "tcp", SrcPort: 10004, DestIP: "192.168.1.1", DestPort: 443, GuardExit: true},                        // private user: blocked
		{Proto: "tcp", SrcPort: 10005, DestIP: "192.168.1.1", DestPort: 443, GuardExit: true, AllowPrivate: true},    // private admin: ok
		{Proto: "tcp", SrcPort: 10006, DestIP: "10.0.0.1", DestPort: 443},                                            // unguarded relay hop: ok
		{Proto: "tcp", SrcPort: 10007, DestHost: "pending.example", DestPort: 443, GuardExit: true},                  // unresolved: not this partition's job
	}
	applyable, blocked := partitionGuarded(rules)
	if len(blocked) != 3 {
		t.Fatalf("blocked = %d, want 3: %+v", len(blocked), blocked)
	}
	gotPorts := map[int]bool{}
	for _, r := range applyable {
		gotPorts[r.SrcPort] = true
	}
	for _, p := range []int{10001, 10005, 10006, 10007} {
		if !gotPorts[p] {
			t.Errorf("port %d should be applyable", p)
		}
	}
	for _, p := range []int{10002, 10003, 10004} {
		if gotPorts[p] {
			t.Errorf("port %d should be held back", p)
		}
	}
}
