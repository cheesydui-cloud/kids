package daemon

import (
	"encoding/json"
	"net"
	"os"
	"testing"
)

// v0.25.9: the status payload must carry the NAT-shape evidence —
// this machine's own IPv4 interface addresses and the effective
// GatewayIP of the applied config — so the panel card can show the
// NIC list and flag a public gateway IP that lives on the provider's
// NAT instead of on a local NIC.

func TestV0259StatusCarriesLocalAddrsAndGatewayIP(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	if err := os.WriteFile(m.statusPath(), []byte(`{"running":true,"profile":"default"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m.cfgRaw = []byte(`{"profiles":[{"name":"default","gateway_ip":"82.40.32.51"}]}`)

	st := m.Status()
	if st == nil {
		t.Fatal("Status() = nil")
	}
	var merged struct {
		LocalAddrs []string `json:"local_addrs"`
		GatewayIP  string   `json:"gateway_ip"`
	}
	if err := json.Unmarshal(st.Status, &merged); err != nil {
		t.Fatalf("status JSON: %v", err)
	}
	if merged.GatewayIP != "82.40.32.51" {
		t.Fatalf("gateway_ip = %q, want the applied config's 82.40.32.51", merged.GatewayIP)
	}
	// local_addrs must be exactly what the enumerator sees on this
	// host (hosts with no non-loopback IPv4 legitimately report none).
	want := localIPv4Addrs()
	if len(want) == 0 {
		if len(merged.LocalAddrs) != 0 {
			t.Fatalf("local_addrs = %v, host enumerator reports none", merged.LocalAddrs)
		}
		return
	}
	if len(merged.LocalAddrs) != len(want) {
		t.Fatalf("local_addrs = %v, want %v", merged.LocalAddrs, want)
	}
	for i, a := range merged.LocalAddrs {
		if a != want[i] {
			t.Fatalf("local_addrs = %v, want %v", merged.LocalAddrs, want)
		}
		if ip := net.ParseIP(a); ip == nil || ip.To4() == nil || ip.IsLoopback() {
			t.Fatalf("local_addrs contains a non-IPv4 or loopback entry: %q", a)
		}
	}
}

func TestV0259StatusOmitsGatewayIPWhenConfigHasNone(t *testing.T) {
	r := &fakeCellgwNftRunner{}
	m := newCellgwTestManager(t, r)
	if err := os.WriteFile(m.statusPath(), []byte(`{"running":true,"profile":"default"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// No cfgRaw at all (agent never received a config): the key must
	// be absent, not empty-string — the card treats absence as "old
	// agent / unknown" and renders nothing.
	st := m.Status()
	if st == nil {
		t.Fatal("Status() = nil")
	}
	var merged map[string]any
	if err := json.Unmarshal(st.Status, &merged); err != nil {
		t.Fatalf("status JSON: %v", err)
	}
	if _, ok := merged["gateway_ip"]; ok {
		t.Fatalf("gateway_ip must be omitted when no config was applied: %s", st.Status)
	}
}

func TestV0259IPv4AddrStrings(t *testing.T) {
	mk := func(s string) *net.IPNet {
		// ParseCIDR's second return is the NETWORK address; interface
		// Addrs() values carry the host address — keep the first.
		ip, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		return &net.IPNet{IP: ip, Mask: ipnet.Mask}
	}
	got := ipv4AddrStrings([]net.Addr{
		mk("10.0.0.5/24"),
		mk("82.40.32.51/32"),
		mk("10.0.0.5/24"),    // duplicate
		mk("127.0.0.1/8"),    // loopback: excluded
		mk("2001:db8::1/64"), // IPv6: excluded
		mk("192.168.1.10/24"),
		&net.IPAddr{IP: net.ParseIP("172.16.0.9")},
		&net.IPAddr{IP: net.ParseIP("::1")}, // loopback v6: excluded
	})
	want := []string{"10.0.0.5", "172.16.0.9", "192.168.1.10", "82.40.32.51"}
	if len(got) != len(want) {
		t.Fatalf("ipv4AddrStrings = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ipv4AddrStrings = %v, want %v", got, want)
		}
	}
}
