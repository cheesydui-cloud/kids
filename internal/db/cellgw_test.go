package db

import (
	"testing"
	"time"
)

func TestCellgwConfigRoundTrip(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	enabled, raw, err := GetCellgwConfig(d, 7)
	if err != nil {
		t.Fatal(err)
	}
	if enabled || raw != "" {
		t.Fatalf("fresh node: enabled=%v raw=%q, want false/\"\"", enabled, raw)
	}

	doc := `{"profiles":[{"name":"default","domain":"gw.example.com"}]}`
	if err := SetCellgwConfig(d, 7, true, doc); err != nil {
		t.Fatal(err)
	}
	enabled, raw, err = GetCellgwConfig(d, 7)
	if err != nil {
		t.Fatal(err)
	}
	if !enabled || raw != doc {
		t.Fatalf("round trip: enabled=%v raw=%q", enabled, raw)
	}
	// Other nodes unaffected.
	if en2, raw2, _ := GetCellgwConfig(d, 8); en2 || raw2 != "" {
		t.Fatal("config leaked across nodes")
	}
}

func TestCellgwStatusUpsertExtractsCounters(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	status := []byte(`{"running":true,"counters":{"queries":42,"gateway_answers":7}}`)
	if err := UpsertCellgwStatus(d, 3, true, 2, "", status); err != nil {
		t.Fatal(err)
	}
	row, err := GetCellgwStatus(d, 3)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil || !row.Running || row.Restarts != 2 {
		t.Fatalf("bad row: %+v", row)
	}
	if string(row.Counters) != `{"queries":42,"gateway_answers":7}` {
		t.Fatalf("counters not extracted: %s", row.Counters)
	}
	// Upsert overwrites.
	if err := UpsertCellgwStatus(d, 3, false, 3, "boom", status); err != nil {
		t.Fatal(err)
	}
	row, _ = GetCellgwStatus(d, 3)
	if row.Running || row.Restarts != 3 || row.LastError != "boom" {
		t.Fatalf("upsert did not overwrite: %+v", row)
	}
	if row2, _ := GetCellgwStatus(d, 99); row2 != nil {
		t.Fatal("unknown node must return nil row")
	}
}

func TestCellgwDownloadTokenLifecycle(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	token, err := CreateCellgwDownload(d, 5, "default", CellgwVariantCellular, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(token) < 32 {
		t.Fatalf("token too short: %q", token)
	}
	nodeID, profile, variant, ok, err := LookupCellgwDownload(d, token)
	if err != nil || !ok || nodeID != 5 || profile != "default" || variant != CellgwVariantCellular {
		t.Fatalf("lookup: node=%d profile=%q variant=%q ok=%v err=%v", nodeID, profile, variant, ok, err)
	}
	if _, _, _, ok, _ := LookupCellgwDownload(d, "deadbeef"); ok {
		t.Fatal("unknown token must not resolve")
	}
	expired, err := CreateCellgwDownload(d, 5, "default", CellgwVariantCellular, -time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, _ := LookupCellgwDownload(d, expired); ok {
		t.Fatal("expired token must not resolve")
	}
}

func TestCellgwDownloadVariantsCoexist(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Both variants can be minted for the same node/profile; each
	// token resolves to its own variant and neither clobbers the other.
	cellular, err := CreateCellgwDownload(d, 7, "default", CellgwVariantCellular, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	all, err := CreateCellgwDownload(d, 7, "default", CellgwVariantAll, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if cellular == all {
		t.Fatal("variants must get distinct tokens")
	}
	if _, _, v, ok, err := LookupCellgwDownload(d, cellular); err != nil || !ok || v != CellgwVariantCellular {
		t.Fatalf("cellular token: variant=%q ok=%v err=%v", v, ok, err)
	}
	if _, _, v, ok, err := LookupCellgwDownload(d, all); err != nil || !ok || v != CellgwVariantAll {
		t.Fatalf("all token: variant=%q ok=%v err=%v", v, ok, err)
	}
	// An empty variant defaults to cellular.
	def, err := CreateCellgwDownload(d, 7, "default", "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, v, ok, err := LookupCellgwDownload(d, def); err != nil || !ok || v != CellgwVariantCellular {
		t.Fatalf("default token: variant=%q ok=%v err=%v", v, ok, err)
	}
}
