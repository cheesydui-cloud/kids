package server

import (
	"strings"
	"testing"

	"nft/internal/db"
)

func TestBuildMobileconfigCellular(t *testing.T) {
	body := buildMobileconfig("gw.example.com", "203.0.113.7", db.CellgwVariantCellular)
	for _, want := range []string{
		"com.apple.dnsSettings.managed",
		"<string>TLS</string>",
		"<string>gw.example.com</string>",
		"<string>203.0.113.7</string>",
		"PayloadVersion",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("cellular mobileconfig missing %q", want)
		}
	}
	// Cellular scoping: OnDemandRules must connect on Cellular and
	// disconnect on Wi-Fi.
	if !strings.Contains(body, "<key>OnDemandRules</key>") {
		t.Error("cellular variant must carry OnDemandRules")
	}
	if !strings.Contains(body, "<key>InterfaceTypeMatch</key>\n\t\t\t\t\t\t<string>Cellular</string>") {
		t.Error("cellular variant must match InterfaceTypeMatch=Cellular")
	}
	if !strings.Contains(body, "<string>Disconnect</string>") || !strings.Contains(body, "<string>WiFi</string>") {
		t.Error("cellular variant must disconnect on Wi-Fi")
	}
	// Exactly one payload, and it must not carry a root certificate.
	if strings.Contains(body, "com.apple.security.root") || strings.Contains(body, "PayloadContent</key>\n\t<data>") {
		t.Error("mobileconfig must not install a root certificate")
	}
	if n := strings.Count(body, "dnsSettings.managed"); n != 1 {
		t.Errorf("expected exactly one DNS payload, got %d", n)
	}
}

func TestBuildMobileconfigAll(t *testing.T) {
	body := buildMobileconfig("gw.example.com", "203.0.113.7", db.CellgwVariantAll)
	// Same DNS payload as the cellular variant.
	for _, want := range []string{
		"com.apple.dnsSettings.managed",
		"<string>TLS</string>",
		"<string>gw.example.com</string>",
		"<string>203.0.113.7</string>",
		"PayloadVersion",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("all-network mobileconfig missing %q", want)
		}
	}
	// No interface scoping at all: the DNS settings apply everywhere,
	// so there must be no OnDemandRules and no cellular restriction.
	for _, unwanted := range []string{"OnDemandRules", "InterfaceTypeMatch", "<string>Cellular</string>"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("all-network variant must not contain %q", unwanted)
		}
	}
	if strings.Contains(body, "com.apple.security.root") {
		t.Error("mobileconfig must not install a root certificate")
	}
	if n := strings.Count(body, "dnsSettings.managed"); n != 1 {
		t.Errorf("expected exactly one DNS payload, got %d", n)
	}
}

func TestBuildMobileconfigVariantsCoexist(t *testing.T) {
	cellular := buildMobileconfig("gw.example.com", "203.0.113.7", db.CellgwVariantCellular)
	all := buildMobileconfig("gw.example.com", "203.0.113.7", db.CellgwVariantAll)
	// Distinct payload identifiers, so installing one variant on a
	// phone does not replace the other.
	if !strings.Contains(all, "com.kids.cellgw.dns.all") || !strings.Contains(all, "com.kids.cellgw.all") {
		t.Error("all-network variant must use .all payload identifiers")
	}
	if strings.Contains(cellular, ".all") {
		t.Error("cellular variant must not use .all payload identifiers")
	}
	// An empty variant falls back to the cellular rendering (UUIDs are
	// random per render, so compare the scoping markers only).
	fallback := buildMobileconfig("gw.example.com", "203.0.113.7", "")
	if !strings.Contains(fallback, "<key>OnDemandRules</key>") {
		t.Error("empty variant must render as cellular")
	}
}

func TestBuildMobileconfigEscapesDomain(t *testing.T) {
	for _, variant := range []string{db.CellgwVariantCellular, db.CellgwVariantAll} {
		body := buildMobileconfig("gw<x>.example.com", "203.0.113.7", variant)
		if strings.Contains(body, "gw<x>") {
			t.Fatalf("variant %s: domain was not XML-escaped", variant)
		}
		if !strings.Contains(body, "gw&lt;x&gt;.example.com") {
			t.Fatalf("variant %s: escaped domain missing", variant)
		}
	}
}
