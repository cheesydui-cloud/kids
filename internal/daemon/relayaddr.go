package daemon

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// controlProxyFor reports the http(s) proxy a dial to rawURL would use.
// Socks and a no_proxy bypass both return empty: the long-running websocket
// either does not use them, or the panel then sees this node's own address.
func controlProxyFor(rawURL string) string {
	probe := rawURL
	switch {
	case strings.HasPrefix(probe, "wss://"):
		probe = "https://" + strings.TrimPrefix(probe, "wss://")
	case strings.HasPrefix(probe, "ws://"):
		probe = "http://" + strings.TrimPrefix(probe, "ws://")
	}
	req, err := http.NewRequest(http.MethodGet, probe, nil)
	if err != nil {
		return ""
	}
	u, err := http.ProxyFromEnvironment(req)
	if err != nil || u == nil || u.Host == "" {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.String()
	default:
		return ""
	}
}

func proxyHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil || u.URL == nil {
		return ""
	}
	return strings.Trim(u.URL.Hostname(), "[]")
}

func publicIPv4(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	if v4.IsPrivate() || v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsMulticast() || v4.IsUnspecified() {
		return false
	}
	// CGNAT 100.64.0.0/10 is not a reachable address for the previous hop.
	if v4[0] == 100 && v4[1]&0xc0 == 64 {
		return false
	}
	if v4[0] == 0 || v4[0] >= 224 {
		return false
	}
	return true
}

func sameIP(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	ia, ib := net.ParseIP(a), net.ParseIP(b)
	if ia != nil && ib != nil {
		return ia.Equal(ib)
	}
	return strings.EqualFold(a, b)
}

func skipIface(name string) bool {
	n := strings.ToLower(name)
	if n == "lo" {
		return true
	}
	for _, p := range []string{"docker", "br-", "veth", "cni", "flannel", "kube", "virbr", "tun", "tap"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// localPublicIPv4 returns a global unicast IPv4 on a real NIC, skipping skip.
func localPublicIPv4(skip string) string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || skipIface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet == nil {
				continue
			}
			s := ipnet.IP.String()
			if publicIPv4(s) && !sameIP(s, skip) {
				return s
			}
		}
	}
	return ""
}

var metadataClient = &http.Client{
	Timeout: 1200 * time.Millisecond,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		Proxy: nil, // metadata must not leave through the exit proxy
		DialContext: (&net.Dialer{
			Timeout: 800 * time.Millisecond,
		}).DialContext,
		DisableKeepAlives: true,
	},
}

var metadataURLs = []string{
	"http://metadata.tencentyun.com/latest/meta-data/public-ipv4",
	"http://100.100.100.200/latest/meta-data/eipv4",
	"http://169.254.169.254/latest/meta-data/public-ipv4",
}

func fetchPublicIPv4(ctx context.Context, rawURL, skip string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return ""
	}
	resp, err := metadataClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64))
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return ""
	}
	ip := strings.TrimSpace(string(b))
	if i := strings.IndexAny(ip, " \t\r\n"); i >= 0 {
		ip = strings.TrimSpace(ip[:i])
	}
	if !publicIPv4(ip) || sameIP(ip, skip) {
		return ""
	}
	return ip
}

func metadataPublicIPv4(skip string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	ch := make(chan string, 1)
	var wg sync.WaitGroup
	for _, raw := range metadataURLs {
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			ip := fetchPublicIPv4(ctx, u, skip)
			if ip == "" {
				return
			}
			select {
			case ch <- ip:
			default:
			}
		}(raw)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case ip := <-ch:
		cancel()
		return ip
	case <-done:
		select {
		case ip := <-ch:
			return ip
		default:
			return ""
		}
	case <-ctx.Done():
		return ""
	}
}

// discoverReachableV4 is the address other hops should use when the control
// channel is proxied. A local public NIC wins. Cloud metadata is only queried
// when a proxy is in use, so a normal direct node does not wait on it.
func discoverReachableV4(proxyRaw string) string {
	skip := proxyHost(proxyRaw)
	if ip := localPublicIPv4(skip); ip != "" {
		return ip
	}
	if strings.TrimSpace(proxyRaw) == "" {
		return ""
	}
	return metadataPublicIPv4(skip)
}
