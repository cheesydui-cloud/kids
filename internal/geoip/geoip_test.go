package geoip

import "testing"

// Expectations verified against the embedded DB-IP lite table itself
// (dbip-country-lite-2027-01): each IP sits inside the range noted.
func TestCountryKnownIPs(t *testing.T) {
	cases := map[string]string{
		"133.11.1.1":     "JP", // 133.0.0.0-133.157.7.255
		"8.8.8.8":        "US", // 8.7.245.0-8.8.235.255
		"1.0.1.1":        "CN", // 1.0.1.0-1.0.3.255
		"1.0.0.1":        "AU", // 1.0.0.0-1.0.0.255
		"5.133.110.7":    "PL", // 5.133.110.0-5.133.110.255
		"217.6.100.1":    "DE", // 217.6.34.0-217.7.101.191
		"2001::1":        "US", // 2001::-2001:0:ffff:ffff:ffff:ffff:ffff:ffff
		"2001:1::1":      "CH", // 2001:1::-2001:1:ffff:ffff:ffff:ffff:ffff:ffff
		"10.0.0.1":       "",   // ZZ in the source table: reserved, no country
		"203.0.113.5":    "",   // TEST-NET-3, ZZ
		"192.168.1.1":    "",   // private
		"not-an-ip":      "",
		"example.com":    "",
		"::ffff:8.8.8.8": "US", // 4-in-6 unmaps
	}
	for in, want := range cases {
		if got := CountryOf(in); got != want {
			t.Errorf("CountryOf(%q) = %q, want %q", in, got, want)
		}
	}
}
