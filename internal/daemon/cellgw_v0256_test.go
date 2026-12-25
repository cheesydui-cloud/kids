package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"nft/internal/cellgw"
)

// v0.25.6: an empty GatewayIP used to be folded into the ports
// precheck as a blocking "conflict", masking the real port verdict.
// It is its own section now (gateway), and the ports section reports
// ports only. These tests pin both halves on documents shaped like
// the production failure: GatewayIP empty because neither the
// server-side fill nor the daemon fallback could produce one.

func precheckGatewaySect(t *testing.T, m *CellgwManager) map[string]any {
	t.Helper()
	out := statusJSON(t, m)
	pc, ok := out["precheck"].(map[string]any)
	if !ok {
		t.Fatalf("status has no precheck: %v", out)
	}
	gw, ok := pc["gateway"].(map[string]any)
	if !ok {
		t.Fatalf("precheck has no gateway section: %v", pc)
	}
	return gw
}

func precheckPortsSect(t *testing.T, m *CellgwManager) map[string]any {
	t.Helper()
	out := statusJSON(t, m)
	pc, ok := out["precheck"].(map[string]any)
	if !ok {
		t.Fatalf("status has no precheck: %v", out)
	}
	ports, ok := pc["ports"].(map[string]any)
	if !ok {
		t.Fatalf("precheck has no ports section: %v", pc)
	}
	return ports
}

// Ports are free but GatewayIP is empty: ports must PASS (its
// verdict is about ports only) and the gateway section must carry
// the failure, with the consequence spelled out.
func TestCellgwPrecheckPortsIgnoreMissingGatewayIP(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	m.portsFn = func() map[int]string { return nil }

	prof := cellgw.DefaultProfile()
	prof.Domain = "nnb.example.com"
	prof.GatewayIP = "" // the production gap
	prof.DoTAddr = "127.0.0.1:18531"
	prof.TakeoverAddr = "127.0.0.1:15099"
	prof.ExitKind = cellgw.ExitDirect
	raw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	m.Precheck(raw)

	ports := precheckPortsSect(t, m)
	if ports["ok"] != true {
		t.Fatalf("ports = %+v, want ok=true (no port conflict; gateway gap is not a port problem)", ports)
	}
	if strings.Contains(ports["detail"].(string), "网关公网 IP") {
		t.Fatalf("ports detail still carries the gateway complaint: %v", ports)
	}
	if blocking, _ := ports["blocking"].([]any); len(blocking) != 0 {
		t.Fatalf("ports blocking = %+v, want none", blocking)
	}

	gw := precheckGatewaySect(t, m)
	if gw["ok"] != false {
		t.Fatalf("gateway = %+v, want ok=false for an empty GatewayIP", gw)
	}
	if !strings.Contains(gw["detail"].(string), "定不下来") || !strings.Contains(gw["detail"].(string), "没法回答给手机") {
		t.Fatalf("gateway detail = %q, want the gap and its consequence in Chinese", gw["detail"])
	}
}

// A document the server filled (IP + source stamp) echoes back as a
// passing gateway section carrying both values for reconciliation.
func TestCellgwPrecheckGatewayEchoesFilledIP(t *testing.T) {
	m := newCellgwTestManager(t, &fakeCellgwNftRunner{})
	m.portsFn = func() map[int]string { return nil }

	prof := cellgw.DefaultProfile()
	prof.Domain = "nnb.example.com"
	prof.GatewayIP = "82.40.32.51"
	prof.GatewayIPSource = "node"
	prof.DoTAddr = "127.0.0.1:18532"
	prof.TakeoverAddr = "127.0.0.1:15098"
	prof.ExitKind = cellgw.ExitDirect
	raw, err := json.Marshal(cellgw.NodeConfig{Profiles: []cellgw.ProfileConfig{prof}})
	if err != nil {
		t.Fatal(err)
	}
	m.Precheck(raw)

	gw := precheckGatewaySect(t, m)
	if gw["ok"] != true {
		t.Fatalf("gateway = %+v, want ok=true", gw)
	}
	if gw["ip"] != "82.40.32.51" || gw["source"] != "node" {
		t.Fatalf("gateway echo = %+v, want ip 82.40.32.51 / source node", gw)
	}
}
