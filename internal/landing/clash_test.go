package landing

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestClashProxyYAMLVLESS(t *testing.T) {
	uri := "vless://uuid-1@relay.example:10001?security=reality&sni=a.com&pbk=pk&sid=ab&type=tcp#HK"
	y, ok := ClashProxyYAML(uri, "alice-中转")
	if !ok {
		t.Fatal("expected yaml")
	}
	for _, want := range []string{
		`name: "alice-中转"`,
		"type: vless",
		"server: relay.example",
		"port: 10001",
		"uuid: uuid-1",
		"reality-opts:",
	} {
		if !strings.Contains(y, want) {
			t.Errorf("yaml missing %q\n%s", want, y)
		}
	}
}

func TestClashProxyYAMLSocks5(t *testing.T) {
	y, ok := ClashProxyYAML("socks5://alice:s3cret@relay.example:20001#S5", "test-8月30日")
	if !ok {
		t.Fatal("socks5 should convert")
	}
	for _, want := range []string{
		`name: "test-8月30日"`,
		"type: socks5",
		"server: relay.example",
		"port: 20001",
		`username: "alice"`,
		`password: "s3cret"`,
	} {
		if !strings.Contains(y, want) {
			t.Errorf("yaml missing %q\n%s", want, y)
		}
	}
}

func TestClashProfilePacksMixedProtocols(t *testing.T) {
	y := ClashProfile([]NamedURI{
		{Name: "ss-1", URI: "ss://YWVzLTI1Ni1nY206cGFzcw==@1.2.3.4:443#ss"},
		{Name: "s5-2", URI: "socks5://u:p@relay.example:10002#s5"},
		{Name: "vl-3", URI: "vless://uuid@relay.example:10003?security=tls&sni=a.com#vl"},
	})
	if strings.Count(y, "type: ") < 3 {
		t.Fatalf("expected 3 proxies:\n%s", y)
	}
	if !strings.Contains(y, "type: ss") || !strings.Contains(y, "type: socks5") || !strings.Contains(y, "type: vless") {
		t.Fatalf("missing types:\n%s", y)
	}
	if !strings.Contains(y, `- "ss-1"`) || !strings.Contains(y, `- "s5-2"`) || !strings.Contains(y, `- "vl-3"`) {
		t.Fatalf("proxy-groups missing names:\n%s", y)
	}
}

func TestClashProxyYAMLMierus(t *testing.T) {
	y, ok := ClashProxyYAML("mierus://alice:s3cret@per-year.cnodelink.com?profile=pv2-1062&port=10401&protocol=TCP#pv2-1062", "水宝宝-1-9月6日")
	if !ok {
		t.Fatal("mierus should convert for Mihomo")
	}
	for _, want := range []string{
		`name: "水宝宝-1-9月6日"`,
		"type: mieru",
		"server: per-year.cnodelink.com",
		"port: 10401",
		"transport: TCP",
		`username: "alice"`,
		`password: "s3cret"`,
	} {
		if !strings.Contains(y, want) {
			t.Errorf("yaml missing %q\n%s", want, y)
		}
	}
}

func TestClashProxyYAMLUnsupported(t *testing.T) {
	if _, ok := ClashProxyYAML("naive+https://u:p@1.2.3.4:443#s", "s"); ok {
		t.Fatal("naive should not convert")
	}
}

func TestEncodeURISubscriptionRoundTrip(t *testing.T) {
	uris := []string{
		"vless://a@h:1#one",
		"ss://YWVzLTI1Ni1nY206cGFzcw@h:2#two",
	}
	body := EncodeURISubscription(uris)
	got := DecodeSubscription([]byte(body))
	if len(got) != 2 || got[0] != uris[0] || got[1] != uris[1] {
		t.Fatalf("roundtrip = %#v", got)
	}
}

func TestClashProfileEmpty(t *testing.T) {
	y := ClashProfile(nil)
	if !strings.Contains(y, "proxies:") || !strings.Contains(y, "MATCH,PROXY") {
		t.Fatalf("profile =\n%s", y)
	}
}

// P-2: a poisoned field (raw newline / control chars / invalid UTF-8) must
// stay inside its double-quoted scalar — it may not inject new keys into
// the subscription YAML or break the document structure.
func TestYAMLQuotedEscapesControlChars(t *testing.T) {
	cases := map[string]string{
		"plain":                        `"plain"`,
		"a\nb":                         `"a\nb"`,
		"a\rb":                         `"a\rb"`,
		"a\tb":                         `"a\tb"`,
		"a\x01b":                       `"a\x01b"`,
		`q"q`:                          `"q\"q"`,
		`back\slash`:                   `"back\\slash"`,
		"bad\xffutf":                   "\"bad\ufffdutf\"",
		"evil\nskip-cert-verify: true": `"evil\nskip-cert-verify: true"`,
	}
	for in, want := range cases {
		if got := yamlQuoted(in); got != want {
			t.Errorf("yamlQuoted(%q) = %q, want %q", in, got, want)
		}
		if strings.ContainsFunc(yamlQuoted(in), isControlRune) {
			t.Errorf("yamlQuoted(%q) still contains a raw control character: %q", in, yamlQuoted(in))
		}
	}
}

func TestClashProxyYAMLPoisonedNameStaysOneScalar(t *testing.T) {
	// vmess ps carrying a newline + an injected key: the generated proxy
	// entry must keep exactly the line count of a clean entry and must not
	// grow a real skip-cert-verify key.
	payload := `{"v":"2","ps":"evil\nskip-cert-verify: true","add":"h.example","port":"443","id":"uuid-1","aid":"0","scy":"auto","net":"tcp","tls":""}`
	uri := "vmess://" + base64.StdEncoding.EncodeToString([]byte(payload))
	y, ok := ClashProxyYAML(uri, "")
	if !ok {
		t.Fatal("expected yaml")
	}
	clean, _ := ClashProxyYAML("vmess://"+base64.StdEncoding.EncodeToString([]byte(
		`{"v":"2","ps":"evil","add":"h.example","port":"443","id":"uuid-1","aid":"0","scy":"auto","net":"tcp","tls":""}`)), "")
	if got, want := strings.Count(y, "\n"), strings.Count(clean, "\n"); got != want {
		t.Fatalf("poisoned entry has %d lines, clean has %d\n%s", got, want, y)
	}
	for _, line := range strings.Split(y, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "skip-cert-verify:") && !strings.Contains(line, "name:") {
			t.Fatalf("injected key escaped its scalar:\n%s", y)
		}
	}
	if !strings.Contains(y, `name: "evil\nskip-cert-verify: true"`) {
		t.Fatalf("name scalar not escaped as expected:\n%s", y)
	}
}
