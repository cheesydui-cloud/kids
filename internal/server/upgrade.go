package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"nft/internal/agentbin"
	"nft/internal/db"
	"nft/internal/installscript"
	"nft/internal/wsproto"
)

// agentRepo / agentCacheRoot locate the nft-agent the panel serves. Since the
// split the panel no longer embeds the agent; it fetches the asset for its own
// release version from the GitHub release once, caches it on disk, and lets
// nodes pull it over HTTP (/v1/binary) so they never reach GitHub themselves.
const (
	agentRepo      = "cheesydui-cloud/kids"
	agentCacheRoot = "/var/lib/nft/agent-cache"
	maxAgentBytes  = 64 << 20
)

// agentArtifact is the nft-agent binary the panel would push: the asset for the
// panel's own release version, with its sha256.
type agentArtifact struct {
	Version string
	SHA     string
	Data    []byte

	// gzData/gzSHA are the gzip-compressed form served by /v1/binary?gz=1,
	// computed once on first use: the binary crosses slow cross-border
	// links to domestic nodes, and ~60% fewer bytes is the cheapest
	// speedup available. gzSHA hashes the compressed bytes (what actually
	// crosses the wire); SHA always hashes the raw binary.
	gzOnce sync.Once
	gzData []byte
	gzSHA  string
	gzErr  error
}

// gzipped returns the cached gzip form of the raw binary and the sha256
// of the compressed bytes.
func (a *agentArtifact) gzipped() ([]byte, string, error) {
	a.gzOnce.Do(func() {
		var buf bytes.Buffer
		zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			a.gzErr = err
			return
		}
		if _, err := zw.Write(a.Data); err != nil {
			a.gzErr = err
			return
		}
		if err := zw.Close(); err != nil {
			a.gzErr = err
			return
		}
		a.gzData = buf.Bytes()
		sum := sha256.Sum256(a.gzData)
		a.gzSHA = hex.EncodeToString(sum[:])
	})
	return a.gzData, a.gzSHA, a.gzErr
}

var (
	agentArtMu     sync.Mutex
	agentArtCache  *agentArtifact
	agentArtByArch = map[string]*agentArtifact{}
)

// buildVersion is injected at link time via -ldflags in release builds so the
// panel reports the release tag (e.g. v2.0.1) instead of a Go pseudo-version.
var buildVersion = ""

func serverVersion() string {
	if buildVersion != "" {
		return buildVersion
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok || bi.Main.Version == "" || bi.Main.Version == "(devel)" {
		return "dev"
	}
	return stripPseudoVersion(bi.Main.Version)
}

// stripPseudoVersion normalises a Go pseudo-version (e.g.
// v0.29.10-0.20260626041818-5dd657947da4) back to its base semver tag so the
// download URL hits an existing GitHub release. A clean tag passes through
// unchanged.
func stripPseudoVersion(v string) string {
	if i := strings.Index(v, "-0.2"); i > 0 {
		v = v[:i]
	}
	if i := strings.Index(v, "+"); i > 0 {
		v = v[:i]
	}
	return v
}

func normalizeAgentArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "amd64", "x86_64", "x64":
		return "amd64"
	case "arm64", "aarch64":
		return "arm64"
	default:
		return "amd64"
	}
}

// loadAgentArtifact returns the default (amd64) nft-agent for the panel's
// release. Used by upgrade status and older callers that don't know node arch.
func (s *Server) loadAgentArtifact() (*agentArtifact, error) {
	return s.loadAgentArtifactFor("amd64")
}

// loadAgentArtifactFor returns nft-agent for linux/$arch. Prefer the binary
// packed into this nft-server at release time so a node never needs GitHub.
func (s *Server) loadAgentArtifactFor(arch string) (*agentArtifact, error) {
	arch = normalizeAgentArch(arch)
	v := serverVersion()
	agentArtMu.Lock()
	defer agentArtMu.Unlock()
	if cached, ok := agentArtByArch[arch]; ok && cached != nil && cached.Version == v {
		return cached, nil
	}
	if agentArtCache != nil && agentArtCache.Version == v && arch == "amd64" {
		return agentArtCache, nil
	}

	if data, ok := agentbin.Linux(arch); ok {
		sum := sha256.Sum256(data)
		art := &agentArtifact{Version: v, SHA: hex.EncodeToString(sum[:]), Data: data}
		agentArtByArch[arch] = art
		if arch == "amd64" {
			agentArtCache = art
		}
		return art, nil
	}

	if v == "dev" {
		return nil, errors.New("dev 构建未内置 agent，无法推送升级")
	}
	data, sha, err := fetchAgentBinary(v, arch)
	if err != nil {
		return nil, err
	}
	art := &agentArtifact{Version: v, SHA: sha, Data: data}
	agentArtByArch[arch] = art
	if arch == "amd64" {
		agentArtCache = art
	}
	return art, nil
}

// fetchAgentBinary loads nft-agent for version+arch from the on-disk cache, else
// downloads it from the GitHub release and verifies it against that release's
// SHA256SUMS before caching. Only used when this panel was not built with
// embedded agents (dev / old install).
func fetchAgentBinary(version, arch string) ([]byte, string, error) {
	arch = normalizeAgentArch(arch)
	asset := "nft-agent-linux-" + arch
	cacheBin := filepath.Join(agentCacheRoot, version, asset)
	if data, err := os.ReadFile(cacheBin); err == nil {
		sum := sha256.Sum256(data)
		return data, hex.EncodeToString(sum[:]), nil
	}
	base := fmt.Sprintf("https://github.com/%s/releases/download/%s", agentRepo, version)
	want, err := fetchSumFor(base+"/SHA256SUMS", asset)
	if err != nil && arch == "amd64" {
		// v0.1.0 only published the unsuffixed name.
		want, err = fetchSumFor(base+"/SHA256SUMS", "nft-agent")
		asset = "nft-agent"
	}
	if err != nil {
		return nil, "", err
	}
	data, err := httpGetBytes(base + "/" + asset)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if want != "" && got != want {
		return nil, "", fmt.Errorf("nft-agent sha256 校验失败: got %s want %s", got, want)
	}
	if err := os.MkdirAll(filepath.Dir(cacheBin), 0o755); err == nil {
		_ = os.WriteFile(cacheBin, data, 0o755)
	}
	return data, got, nil
}

// fetchSumFor pulls the sha256 for name out of a SHA256SUMS file at url.
func fetchSumFor(url, name string) (string, error) {
	body, err := httpGetBytes(url)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(body), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == name {
			return f[0], nil
		}
	}
	return "", fmt.Errorf("SHA256SUMS 中未找到 %s", name)
}

func httpGetBytes(url string) ([]byte, error) {
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAgentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	if int64(len(data)) > maxAgentBytes {
		return nil, fmt.Errorf("GET %s: body exceeds %d bytes", url, maxAgentBytes)
	}
	return data, nil
}

// normalizePanelBaseURL turns a stored panel_url into an absolute base the agent
// can GET. Operators often save bare "host:port" (no scheme); concatenating that
// with "/v1/binary" yields "1.2.3.4:7788/v1/binary", which net/http rejects with
// "first path segment in URL cannot contain colon". Empty input stays empty so
// callers can still fall back to the request host.
func normalizePanelBaseURL(panelURL string) string {
	base := strings.TrimSpace(panelURL)
	if base == "" {
		return ""
	}
	base = strings.TrimRight(base, "/")
	if !strings.Contains(base, "://") {
		// Bare host[:port] — default http so self-hosted IP:port panels work
		// without TLS; operators who terminate TLS should set https:// explicitly.
		base = "http://" + base
	}
	return base
}

// panelBaseURL resolves the panel origin used in upgrade DownloadAt links:
// settings.panel_url (scheme-normalized), else the current HTTP request host.
func panelBaseURL(d *sql.DB, r *http.Request) string {
	if d != nil {
		if v, err := db.GetSetting(d, "panel_url"); err == nil {
			if base := normalizePanelBaseURL(v); base != "" {
				return base
			}
		}
	}
	if r == nil || r.Host == "" {
		return ""
	}
	if !validOriginHost(strings.TrimSpace(r.Host)) {
		return ""
	}
	// Prefer the scheme the browser actually used (common for IP:port panels
	// without TLS). Honor reverse-proxy X-Forwarded-Proto when present.
	scheme := "http"
	if r.TLS != nil || (trustedProxyRequest(r) && strings.EqualFold(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]), "https")) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// upgradeFor builds the Upgrade to send a node: a label-only sync (empty
// DownloadAt) when the node already runs the target binary by sha, else a
// metadata frame that points the agent at the panel's /v1/binary so it
// downloads over plain HTTP.
//
// We intentionally do NOT ship the ~13MB agent inline on the control WS.
// Domestic / high-latency reverse links routinely fail a single multi-MB
// WebSocket write (hubWriteTimeout used to be a hard 10s), which closed the
// connection and surfaced as 「连接在升级期间断开」even though the agent was
// fine. HTTP range-friendly GETs tolerate flaky bandwidth far better.
func upgradeFor(node *db.Node, art *agentArtifact, panelURL, arch string) wsproto.Upgrade {
	if node.AgentSHA != "" && node.AgentSHA == art.SHA {
		return wsproto.Upgrade{Version: art.Version, SHA256: art.SHA}
	}
	base := normalizePanelBaseURL(panelURL)
	return wsproto.Upgrade{
		Version:    art.Version,
		SHA256:     art.SHA,
		Size:       int64(len(art.Data)),
		DownloadAt: base + "/v1/binary?arch=" + normalizeAgentArch(arch),
	}
}

func (s *Server) serveBinary(w http.ResponseWriter, r *http.Request) {
	arch := r.URL.Query().Get("arch")
	if arch == "" {
		arch = r.URL.Query().Get("goarch")
	}
	art, err := s.loadAgentArtifactFor(arch)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Compressed variant (?gz=1): X-SHA256 hashes the gzipped bytes being
	// served (so Range-resume clients verify the stream they resumed),
	// X-Raw-SHA256 carries the raw binary's hash for the post-gunzip
	// check. Clients that never ask for gz — every agent before
	// v0.25.22 — get the raw binary and the original header set,
	// unchanged.
	if r.URL.Query().Get("gz") == "1" {
		gzData, gzSHA, err := art.gzipped()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-SHA256", gzSHA)
		w.Header().Set("X-Raw-SHA256", art.SHA)
		w.Header().Set("X-Agent-Version", art.Version)
		w.Header().Set("X-Agent-Arch", normalizeAgentArch(arch))
		w.Header().Set("Accept-Ranges", "bytes")
		http.ServeContent(w, r, "nft-agent.gz", time.Time{}, bytes.NewReader(gzData))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-SHA256", art.SHA)
	w.Header().Set("X-Agent-Version", art.Version)
	w.Header().Set("X-Agent-Arch", normalizeAgentArch(arch))
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, "nft-agent", time.Time{}, bytes.NewReader(art.Data))
}

func (s *Server) servePo0Exit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, installscript.Po0Exit)
}

func (s *Server) serveInstallAgent(w http.ResponseWriter, r *http.Request) {
	// Prefer the origin the node just used to fetch this script. settings.panel_url
	// is often empty on a fresh panel, which used to bake an empty string and the
	// installer then died with 「缺少面板地址」even though curl already knew the URL.
	base := requestOrigin(r)
	if base == "" {
		base = panelBaseURL(s.DB, r)
	}
	body := strings.ReplaceAll(installscript.AgentInstall, "__KIDS_PANEL_URL__", base)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Kids-Panel", base)
	_, _ = io.WriteString(w, body)
}

// requestOrigin is scheme://host from the incoming request (and forwarded proto/host).
func requestOrigin(r *http.Request) string {
	if r == nil {
		return ""
	}
	trusted := trustedProxyRequest(r)
	host := strings.TrimSpace(r.Host)
	if trusted {
		if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
			if h := strings.TrimSpace(strings.Split(fwd, ",")[0]); h != "" {
				host = h
			}
		}
	}
	if !validOriginHost(host) {
		return ""
	}
	scheme := "http"
	if r.TLS != nil || (trusted && strings.EqualFold(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]), "https")) {
		scheme = "https"
	}
	return scheme + "://" + host
}

func trustedProxyRequest(r *http.Request) bool {
	if r == nil || r.RemoteAddr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && isTrustedProxy(ip)
}

// validOriginHost keeps the value safe for both HTTP URLs and the shell
// installer template. Host headers can contain a port and bracketed IPv6, but
// never shell punctuation, whitespace, a path, or a control character.
func validOriginHost(host string) bool {
	if host == "" || strings.ContainsAny(host, "'\"`$\\;&|/ \t\r\n") {
		return false
	}
	h, p, err := net.SplitHostPort(host)
	if err == nil {
		if h == "" {
			return false
		}
		port, perr := strconv.Atoi(p)
		if perr != nil || port < 1 || port > 65535 {
			return false
		}
		if net.ParseIP(strings.Trim(h, "[]")) != nil {
			return true
		}
		host = h
	} else if strings.Count(host, ":") > 0 {
		return false
	}
	for _, c := range host {
		if !(c == '.' || c == '-' || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return host != ""
}

// upgradeAckTimeout covers download + replace + ack on slow links. The agent
// HTTP download retries/resumes for up to ~8 minutes.
const upgradeAckTimeout = 8 * time.Minute

func (h *Hub) SendUpgrade(nodeID int64, u wsproto.Upgrade) error {
	if !h.beginNodeUpgrade(nodeID) {
		return fmt.Errorf("节点升级正在进行中，请稍候")
	}
	defer h.endNodeUpgrade(nodeID)
	h.mu.RLock()
	ac, ok := h.conns[nodeID]
	h.mu.RUnlock()
	if !ok {
		return fmt.Errorf("节点未连接")
	}

	id := ac.nextID()
	ch := make(chan json.RawMessage, 1)
	ac.pendMu.Lock()
	ac.pending[id] = ch
	ac.pendMu.Unlock()
	defer func() {
		ac.pendMu.Lock()
		delete(ac.pending, id)
		ac.pendMu.Unlock()
	}()

	payload, _ := json.Marshal(u)
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeUpgrade, ID: id, Payload: payload})

	select {
	case raw := <-ch:
		var ack wsproto.UpgradeAck
		if err := json.Unmarshal(raw, &ack); err != nil {
			return fmt.Errorf("malformed upgrade_ack: %w", err)
		}
		if !ack.OK {
			return fmt.Errorf("%s", ack.Error)
		}
		return nil
	case <-time.After(upgradeAckTimeout):
		return fmt.Errorf("升级应答超时")
	case <-ac.closed:
		// Do not treat a drop as success. Domestic reverse links often die
		// mid-download; recording "acked" then shows 「已确认接收」while the
		// process is still the old binary.
		return fmt.Errorf("连接在升级期间断开")
	}
}

// DispatchUpgrade queues the upgrade frame and returns as soon as it is on
// the write buffer. Bulk upgrade uses this so N nodes are not serialized
// behind each agent's HTTP download (up to upgradeAckTimeout each).
func (h *Hub) DispatchUpgrade(nodeID int64, u wsproto.Upgrade) error {
	if h == nil {
		return fmt.Errorf("节点未连接")
	}
	if !h.beginNodeUpgrade(nodeID) {
		return fmt.Errorf("节点升级正在进行中，请稍候")
	}
	h.mu.RLock()
	ac, ok := h.conns[nodeID]
	h.mu.RUnlock()
	if !ok || ac == nil {
		h.endNodeUpgrade(nodeID)
		return fmt.Errorf("节点未连接")
	}
	id := ac.nextID()
	// Register a pending waiter purely to hold the single-flight slot:
	// it is released when the agent's upgrade_ack arrives, the
	// connection drops, or the ack budget expires — the same lifetime
	// SendUpgrade waits synchronously.
	ch := make(chan json.RawMessage, 1)
	ac.pendMu.Lock()
	ac.pending[id] = ch
	ac.pendMu.Unlock()
	go func() {
		defer h.endNodeUpgrade(nodeID)
		defer func() {
			ac.pendMu.Lock()
			delete(ac.pending, id)
			ac.pendMu.Unlock()
		}()
		select {
		case <-ch:
		case <-ac.closed:
		case <-time.After(upgradeAckTimeout):
		}
	}()
	payload, _ := json.Marshal(u)
	ac.enqueueWrite(wsproto.Envelope{Type: wsproto.TypeUpgrade, ID: id, Payload: payload})
	return nil
}
