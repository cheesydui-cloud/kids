package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPublicIPv4RejectsPrivateAndProxy(t *testing.T) {
	if !publicIPv4("203.0.113.9") {
		t.Fatal("documentation address should count as a reachable v4 literal")
	}
	for _, bad := range []string{"10.1.2.3", "192.168.1.1", "172.16.0.4", "100.64.1.1", "127.0.0.1", "169.254.1.1", "0.0.0.0", "224.0.0.1", "2001:db8::1", ""} {
		if publicIPv4(bad) {
			t.Errorf("publicIPv4(%q) = true, want false", bad)
		}
	}
}

func TestProxyHost(t *testing.T) {
	if got := proxyHost("http://177.5.54.5:18443"); got != "177.5.54.5" {
		t.Fatalf("proxyHost = %q", got)
	}
	if got := proxyHost("http://10.8.0.4:18443/"); got != "10.8.0.4" {
		t.Fatalf("proxyHost = %q", got)
	}
	if got := proxyHost(""); got != "" {
		t.Fatalf("empty proxyHost = %q", got)
	}
}

func TestFetchPublicIPv4SkipsProxyAndPrivate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pub":
			w.Write([]byte("203.0.113.9\n"))
		case "/priv":
			w.Write([]byte("10.0.0.8"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if got := fetchPublicIPv4(context.Background(), srv.URL+"/pub", ""); got != "203.0.113.9" {
		t.Fatalf("fetch = %q, want 203.0.113.9", got)
	}
	if got := fetchPublicIPv4(context.Background(), srv.URL+"/pub", "203.0.113.9"); got != "" {
		t.Fatalf("proxy address must not be reported as reachable, got %q", got)
	}
	if got := fetchPublicIPv4(context.Background(), srv.URL+"/priv", ""); got != "" {
		t.Fatalf("private metadata must be ignored, got %q", got)
	}
}

func TestControlProxyForIgnoresDirect(t *testing.T) {
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	if got := controlProxyFor("wss://panel.example/v1/agents"); got != "" {
		t.Fatalf("direct dial reported proxy %q", got)
	}
}
