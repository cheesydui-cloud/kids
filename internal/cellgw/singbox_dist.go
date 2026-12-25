package cellgw

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// sing-box distribution (v0.25.2): the full-protocol exit runs
// through a sing-box binary, so the agent keeps one on the node —
// downloaded from the official SagerNet GitHub releases, verified
// against the sha256 digest the GitHub API publishes for the asset
// (or an operator pin, which must agree with it), installed
// atomically, and reported in status. A failed update never
// masquerades as success: the state names the failure and the
// previously installed version (if any) keeps its own version label.

// DefaultSingBoxVersion is installed when the panel config does not
// name a version. A deliberately conservative, definitely-published
// release; the panel can override it per node.
const DefaultSingBoxVersion = "1.12.0"

const singBoxRepo = "SagerNet/sing-box"

// SingBoxWant is what the panel config asks the distributor for.
type SingBoxWant struct {
	Version string // "" → DefaultSingBoxVersion
	SHA256  string // optional operator pin of the archive sha256 (hex)
}

// SingBoxDistState is the status view of the distributor, merged into
// the child's status report by the daemon as "singbox_dist".
type SingBoxDistState struct {
	State            string `json:"state"` // current | installed | checksum-mismatch | error | not-installed | unmanaged
	WantVersion      string `json:"want_version,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	Error            string `json:"error,omitempty"`
	UpdatedAt        int64  `json:"updated_at,omitempty"`
}

type singBoxMeta struct {
	Version       string `json:"version"`
	ArchiveSHA256 string `json:"archive_sha256"`
	InstalledAt   int64  `json:"installed_at"`
}

// SingBoxDistributor owns <dir>/sing-box + meta.json.
type SingBoxDistributor struct {
	Dir string
	// APIBase overrides the GitHub API root (tests). Empty → https://api.github.com.
	APIBase string
	// DownloadBase, when set, replaces the asset's browser_download_url
	// with DownloadBase + "/" + assetName (tests / mirrors).
	DownloadBase string
	HTTPClient   *http.Client
	GOOS, GOARCH string

	mu    sync.Mutex
	state SingBoxDistState
}

func NewSingBoxDistributor(dir string) *SingBoxDistributor {
	return &SingBoxDistributor{Dir: dir}
}

func (d *SingBoxDistributor) binPath() string  { return filepath.Join(d.Dir, "sing-box") }
func (d *SingBoxDistributor) metaPath() string { return filepath.Join(d.Dir, "meta.json") }

func (d *SingBoxDistributor) httpClient() *http.Client {
	if d.HTTPClient != nil {
		return d.HTTPClient
	}
	return &http.Client{Timeout: 120 * time.Second}
}

func (d *SingBoxDistributor) platform() (string, string) {
	goos, goarch := d.GOOS, d.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
}

func (d *SingBoxDistributor) readMeta() (singBoxMeta, bool) {
	b, err := os.ReadFile(d.metaPath())
	if err != nil {
		return singBoxMeta{}, false
	}
	var m singBoxMeta
	if json.Unmarshal(b, &m) != nil || m.Version == "" {
		return singBoxMeta{}, false
	}
	if _, err := os.Stat(d.binPath()); err != nil {
		return singBoxMeta{}, false
	}
	return m, true
}

// State reports the last known distribution state (derived from the
// on-disk meta when nothing has run yet in this process).
func (d *SingBoxDistributor) State() SingBoxDistState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.State != "" {
		return d.state
	}
	if m, ok := d.readMeta(); ok {
		return SingBoxDistState{State: "current", InstalledVersion: m.Version, UpdatedAt: m.InstalledAt}
	}
	return SingBoxDistState{State: "not-installed"}
}

func (d *SingBoxDistributor) setState(st SingBoxDistState) SingBoxDistState {
	st.UpdatedAt = time.Now().Unix()
	d.state = st
	return st
}

// Ensure returns the path of a sing-box binary at the wanted version,
// installing/updating it first when needed. On failure it returns the
// previously installed binary ("" if none) together with a state that
// names the failure — the caller must surface the state, never treat
// the old binary as the new version.
func (d *SingBoxDistributor) Ensure(ctx context.Context, want SingBoxWant) (string, SingBoxDistState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	version := strings.TrimPrefix(strings.TrimSpace(want.Version), "v")
	if version == "" {
		version = DefaultSingBoxVersion
	}
	pin := strings.ToLower(strings.TrimSpace(want.SHA256))

	if m, ok := d.readMeta(); ok && m.Version == version && (pin == "" || m.ArchiveSHA256 == pin) {
		st := d.setState(SingBoxDistState{State: "current", WantVersion: version, InstalledVersion: m.Version, UpdatedAt: m.InstalledAt})
		return d.binPath(), st
	}

	fail := func(format string, args ...any) (string, SingBoxDistState) {
		msg := fmt.Sprintf(format, args...)
		st := SingBoxDistState{State: "error", WantVersion: version, Error: msg}
		if m, ok := d.readMeta(); ok {
			st.InstalledVersion = m.Version
			st.UpdatedAt = m.InstalledAt
			d.state = st
			return d.binPath(), st
		}
		d.setState(st)
		return "", st
	}

	goos, goarch := d.platform()
	assetName := fmt.Sprintf("sing-box-%s-%s-%s.tar.gz", version, goos, goarch)
	apiBase := strings.TrimRight(d.APIBase, "/")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	relURL := fmt.Sprintf("%s/repos/%s/releases/tags/v%s", apiBase, singBoxRepo, version)
	var rel struct {
		Assets []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Digest             string `json:"digest"`
		} `json:"assets"`
	}
	if err := d.getJSON(ctx, relURL, &rel); err != nil {
		return fail("读取 sing-box 官方发布信息失败: %v", err)
	}
	var dlURL, digest string
	for _, a := range rel.Assets {
		if a.Name == assetName {
			dlURL, digest = a.BrowserDownloadURL, a.Digest
			break
		}
	}
	if dlURL == "" {
		return fail("官方发布 v%s 里没有 %s 资源", version, assetName)
	}
	expected := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(digest)), "sha256:")
	if pin != "" {
		if expected != "" && expected != pin {
			return fail("配置里钉住的 SHA256 与官方发布 digest 不一致，拒绝安装")
		}
		expected = pin
	}
	if expected == "" {
		return fail("官方发布未提供 %s 的 sha256 digest，拒绝未校验安装", assetName)
	}
	if d.DownloadBase != "" {
		dlURL = strings.TrimRight(d.DownloadBase, "/") + "/" + assetName
	}

	if err := os.MkdirAll(d.Dir, 0o755); err != nil {
		return fail("创建分发目录失败: %v", err)
	}
	tmpArc := filepath.Join(d.Dir, ".download.tar.gz.tmp")
	sum, err := d.download(ctx, dlURL, tmpArc)
	if err != nil {
		_ = os.Remove(tmpArc)
		return fail("下载 sing-box 失败: %v", err)
	}
	if sum != expected {
		_ = os.Remove(tmpArc)
		st := SingBoxDistState{State: "checksum-mismatch", WantVersion: version,
			Error: fmt.Sprintf("sha256 校验不一致（期望 %s…，实际 %s…），已丢弃下载，不安装", shortHex(expected), shortHex(sum))}
		if m, ok := d.readMeta(); ok {
			st.InstalledVersion = m.Version
			st.UpdatedAt = m.InstalledAt
			d.state = st
			return d.binPath(), st
		}
		d.setState(st)
		return "", st
	}
	tmpBin := filepath.Join(d.Dir, ".sing-box.tmp")
	if err := extractSingBoxBinary(tmpArc, tmpBin); err != nil {
		_ = os.Remove(tmpArc)
		_ = os.Remove(tmpBin)
		return fail("解包 sing-box 失败: %v", err)
	}
	_ = os.Remove(tmpArc)
	if err := os.Chmod(tmpBin, 0o755); err != nil {
		_ = os.Remove(tmpBin)
		return fail("设置 sing-box 可执行权限失败: %v", err)
	}
	if err := os.Rename(tmpBin, d.binPath()); err != nil {
		_ = os.Remove(tmpBin)
		return fail("安装 sing-box 失败: %v", err)
	}
	meta := singBoxMeta{Version: version, ArchiveSHA256: sum, InstalledAt: time.Now().Unix()}
	if b, err := json.Marshal(meta); err == nil {
		_ = os.WriteFile(d.metaPath(), b, 0o644)
	}
	installed := ProbeSingBoxVersion(d.binPath())
	if installed == "" {
		installed = version
	}
	st := d.setState(SingBoxDistState{State: "installed", WantVersion: version, InstalledVersion: installed})
	return d.binPath(), st
}

func shortHex(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func (d *SingBoxDistributor) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "kids-nft-agent cellgw sing-box distributor")
	resp, err := d.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

func (d *SingBoxDistributor) download(ctx context.Context, url, dest string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "kids-nft-agent cellgw sing-box distributor")
	resp, err := d.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(dest)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, 128<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractSingBoxBinary pulls the sing-box binary out of the official
// release tarball (layout: sing-box-<ver>-<os>-<arch>/sing-box).
func extractSingBoxBinary(archive, dest string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) != "sing-box" {
			continue
		}
		if hdr.Size > 256<<20 {
			return fmt.Errorf("binary in archive implausibly large (%d bytes)", hdr.Size)
		}
		out, err := os.Create(dest)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, io.LimitReader(tr, hdr.Size)); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}
	return fmt.Errorf("archive contains no sing-box binary")
}

var singBoxVersionRe = regexp.MustCompile(`version\s+([0-9]+\.[0-9]+\.[0-9]+[0-9A-Za-z.\-]*)`)

// ProbeSingBoxVersion runs `<bin> version` and parses the version, or
// returns "" when the binary cannot be executed.
func ProbeSingBoxVersion(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return ""
	}
	return ParseSingBoxVersion(string(out))
}

// ParseSingBoxVersion extracts "1.12.0" from `sing-box version` output.
func ParseSingBoxVersion(out string) string {
	m := singBoxVersionRe.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	return m[1]
}
