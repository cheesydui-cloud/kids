package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"nft/internal/wsproto"
)

// beginUpgrade claims the single upgrade slot; endUpgrade frees it.
func (d *Dialer) beginUpgrade() bool { return d.upgradeInFlight.CompareAndSwap(false, true) }
func (d *Dialer) endUpgrade()        { d.upgradeInFlight.Store(false) }

func (d *Dialer) handleUpgrade(ctx context.Context, u wsproto.Upgrade) wsproto.UpgradeAck {
	// Single-flight (audit C-3): a second upgrade frame arriving while
	// one is already running is refused, never queued — both would
	// stage the same .prev backup and pending marker.
	if !d.beginUpgrade() {
		return wsproto.UpgradeAck{Error: "已有升级正在进行中"}
	}
	defer d.endUpgrade()
	log.Printf("upgrade: received version=%s sha256=%s size=%d data=%d from=%s",
		u.Version, u.SHA256, u.Size, len(u.Data), u.DownloadAt)

	// Label-only sync: the panel sends no binary when the running agent's sha
	// already matches the target. Confirm against our own binary (the panel's
	// view may be stale) and, if it holds, just record the new version label —
	// no replace, no restart. On mismatch reject so the panel re-pushes the
	// bytes.
	if len(u.Data) == 0 && u.DownloadAt == "" {
		if u.SHA256 != "" && u.SHA256 == agentSHA() {
			writeAgentIdentity(u.Version, u.SHA256)
			log.Printf("upgrade: already on sha %s, recorded version=%s — restarting to pick up label", u.SHA256, u.Version)
			go restartFn()
			return wsproto.UpgradeAck{OK: true}
		}
		return wsproto.UpgradeAck{Error: "binary sha mismatch; full push required"}
	}

	binary, err := upgradeBinary(u)
	if err != nil {
		log.Printf("upgrade: obtain binary failed: %v", err)
		return wsproto.UpgradeAck{Error: err.Error()}
	}

	exePath, err := os.Executable()
	if err != nil {
		return wsproto.UpgradeAck{Error: "os.Executable: " + err.Error()}
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return wsproto.UpgradeAck{Error: "resolve symlink: " + err.Error()}
	}

	if err := stageUpgradeBackup(exePath, u.Version); err != nil {
		return wsproto.UpgradeAck{Error: "backup binary: " + err.Error()}
	}
	if err := atomicReplace(exePath, binary); err != nil {
		clearUpgradePending()
		return wsproto.UpgradeAck{Error: "replace binary: " + err.Error()}
	}
	// Persist the new identity before restart so the relaunched (reproducible)
	// binary reports the right version label, which it cannot self-derive.
	writeAgentIdentity(u.Version, u.SHA256)
	log.Printf("upgrade: binary replaced at %s (%d bytes), scheduling restart", exePath, len(binary))

	go restartFn()

	return wsproto.UpgradeAck{OK: true}
}

// upgradeBinary returns the new binary for u: the inline Data (sha-verified)
// when present, otherwise an HTTP download from u.DownloadAt. Inline transport
// lets nodes that cannot reach the panel over HTTP still upgrade over the WS
// link; the download path stays for daemons reached by an older panel.
func upgradeBinary(u wsproto.Upgrade) ([]byte, error) {
	if len(u.Data) > 0 {
		sum := sha256.Sum256(u.Data)
		if got := hex.EncodeToString(sum[:]); got != u.SHA256 {
			return nil, fmt.Errorf("sha256 mismatch: got %s, want %s", got, u.SHA256)
		}
		return u.Data, nil
	}
	return downloadBinary(u)
}

// fixUpgradeDownloadURL repairs bare host:port download URLs from older panels
// that omitted the scheme (e.g. "1.2.3.4:7788/v1/binary"), which net/http
// rejects with "first path segment in URL cannot contain colon".
func fixUpgradeDownloadURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return raw
	}
	if strings.Contains(raw, "://") {
		return raw
	}
	return "http://" + raw
}

// gzVariantURL asks the panel for the compressed form of the binary.
// Panels before v0.25.22 ignore the unknown parameter and serve the raw
// binary; downloadBinary detects that from the response headers.
func gzVariantURL(raw string) string {
	if raw == "" || strings.Contains(raw, "gz=") {
		return raw
	}
	if strings.Contains(raw, "?") {
		return raw + "&gz=1"
	}
	return raw + "?gz=1"
}

// parseContentRangeTotal extracts the total length from a
// "bytes <start>-<end>/<total>" Content-Range header (-1 when absent
// or "*").
func parseContentRangeTotal(cr string) int64 {
	i := strings.LastIndex(cr, "/")
	if i < 0 {
		return -1
	}
	total, err := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64)
	if err != nil {
		return -1
	}
	return total
}

func gunzipBytes(data []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, (64<<20)+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > 64<<20 {
		return nil, fmt.Errorf("decompressed binary exceeds %d bytes", 64<<20)
	}
	return raw, nil
}

func downloadBinary(u wsproto.Upgrade) ([]byte, error) {
	// Domestic reverse links often stall mid-file. Resume with Range and retry
	// instead of one 3-minute all-or-nothing GET that dies with the control WS.
	//
	// Since v0.25.22 the download asks for the panel's gzip variant: the
	// resume offsets and retries all track the COMPRESSED stream (fewer
	// bytes over the slow link), the gz stream is verified against the
	// X-SHA256 header, then the gunzipped binary is verified against the
	// upgrade frame's SHA256/Size as before. The mode is pinned by the
	// first response: a panel that predates the gz variant ignores the
	// parameter and serves raw bytes with no X-Raw-SHA256 header, and the
	// download then proceeds exactly as the pre-gz code did. In gz mode
	// the frame's raw SHA must match the panel's X-Raw-SHA256 — a panel
	// serving a different binary than the frame describes is rejected,
	// not trusted.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	url := gzVariantURL(fixUpgradeDownloadURL(u.DownloadAt))
	client := &http.Client{Timeout: 90 * time.Second}

	var buf []byte // bytes of the stream being fetched (gz or raw)
	var streamTotal int64 = -1
	modeKnown, gzMode := false, false
	var gzSHA string
	var lastErr error

	finish := func() ([]byte, error) {
		if gzMode {
			if gzSHA != "" {
				h := sha256.Sum256(buf)
				if got := hex.EncodeToString(h[:]); got != gzSHA {
					return nil, fmt.Errorf("gz sha256 mismatch: got %s, want %s", got, gzSHA)
				}
			}
			raw, err := gunzipBytes(buf)
			if err != nil {
				return nil, fmt.Errorf("gunzip agent binary: %w", err)
			}
			log.Printf("upgrade: gunzipped %d -> %d bytes", len(buf), len(raw))
			if u.SHA256 != "" {
				h := sha256.Sum256(raw)
				if got := hex.EncodeToString(h[:]); got != u.SHA256 {
					return nil, fmt.Errorf("sha256 mismatch: got %s, want %s", got, u.SHA256)
				}
			}
			if u.Size > 0 && int64(len(raw)) != u.Size {
				return nil, fmt.Errorf("raw size mismatch: got %d, want %d", len(raw), u.Size)
			}
			return raw, nil
		}
		h := sha256.Sum256(buf)
		if got := hex.EncodeToString(h[:]); got != u.SHA256 {
			return nil, fmt.Errorf("sha256 mismatch: got %s, want %s", got, u.SHA256)
		}
		return buf, nil
	}

	for attempt := 1; attempt <= 8; attempt++ {
		if ctx.Err() != nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "nft-agent-upgrade")
		if len(buf) > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", len(buf)))
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("GET %s: %w", url, err)
			log.Printf("upgrade: download attempt %d failed: %v", attempt, lastErr)
			time.Sleep(time.Duration(attempt) * time.Second)
			continue
		}
		if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 {
			streamTotal = resp.ContentLength
		} else if resp.StatusCode == http.StatusPartialContent {
			if total := parseContentRangeTotal(resp.Header.Get("Content-Range")); total > 0 {
				streamTotal = total
			}
		}
		// Cap the read at what the current stream still owes us (plus
		// slack), so a lying endpoint cannot balloon memory.
		limit := int64(96 << 20)
		if streamTotal > 0 {
			limit = streamTotal + 1024 - int64(len(buf))
		} else if !gzMode && u.Size > 0 {
			limit = u.Size + 1024 - int64(len(buf))
		}
		if limit < 0 {
			limit = 0
		}
		chunk, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			buf = chunk
		} else if resp.StatusCode == http.StatusPartialContent && len(buf) > 0 {
			buf = append(buf, chunk...)
		} else {
			lastErr = fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
			log.Printf("upgrade: download attempt %d: %v", attempt, lastErr)
			time.Sleep(time.Duration(attempt) * time.Second)
			continue
		}
		// Pin the stream mode from the first successful response (an
		// error response carries none of the binary headers and must not
		// pin anything).
		if !modeKnown {
			if rawSHA := resp.Header.Get("X-Raw-SHA256"); rawSHA != "" {
				if u.SHA256 != "" && rawSHA != u.SHA256 {
					return nil, fmt.Errorf("panel raw sha256 %s does not match upgrade frame %s", rawSHA, u.SHA256)
				}
				gzMode = true
				gzSHA = resp.Header.Get("X-SHA256")
			}
			modeKnown = true
		}
		// Completion: the frame's raw Size is authoritative in raw mode
		// (a truncated 200 body advertises its own short Content-Length);
		// in gz mode the stream's own length is.
		var complete bool
		switch {
		case gzMode && streamTotal > 0:
			complete = int64(len(buf)) >= streamTotal
		case !gzMode && u.Size > 0:
			complete = int64(len(buf)) >= u.Size
		case streamTotal > 0:
			complete = int64(len(buf)) >= streamTotal
		case readErr == nil && resp.StatusCode == http.StatusOK:
			complete = true // body read to EOF, no length advertised
		}
		if readErr != nil || !complete {
			if readErr != nil {
				lastErr = fmt.Errorf("read body: %w", readErr)
			} else if gzMode {
				lastErr = fmt.Errorf("GET %s: short gz body %d < %d", url, len(buf), streamTotal)
			} else {
				lastErr = fmt.Errorf("GET %s: short body %d < %d", url, len(buf), u.Size)
			}
			log.Printf("upgrade: download attempt %d short (%d bytes): %v", attempt, len(buf), lastErr)
			time.Sleep(time.Duration(attempt) * time.Second)
			continue
		}
		log.Printf("upgrade: downloaded %d bytes from %s", len(buf), url)
		return finish()
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("GET %s: exhausted retries", url)
	}
	return nil, lastErr
}

func atomicReplace(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".nft-upgrade-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0755); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

func restartSelf() {
	time.Sleep(time.Second)
	unit := detectUnit()
	log.Printf("upgrade: restarting unit %s", unit)
	// A unit that already hit StartLimitBurst stays failed across binary
	// replacement. Clearing it here is what lets this restart actually run.
	if out, err := exec.Command("systemctl", "reset-failed", unit+".service").CombinedOutput(); err != nil {
		log.Printf("upgrade: reset-failed %s: %v: %s", unit, err, out)
	}
	if out, err := exec.Command(
		"systemd-run", "--no-block", "--",
		"systemctl", "restart", unit,
	).CombinedOutput(); err != nil {
		log.Printf("upgrade: systemd-run restart failed: %v: %s — trying direct restart", err, out)
		exec.Command("systemctl", "restart", unit).Start()
	}
	// Binary is already replaced. Exit so systemd Restart=always relaunches
	// even if we guessed the unit name wrong (nft vs nft-daemon vs nft-agent).
	time.Sleep(2 * time.Second)
	os.Exit(0)
}

func detectUnit() string {
	pid := os.Getpid()
	out, err := exec.Command("systemctl", "status", fmt.Sprintf("%d", pid), "--no-pager", "-l").CombinedOutput()
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if strings.Contains(line, ".service") {
				fields := strings.Fields(line)
				for _, f := range fields {
					f = strings.TrimSuffix(f, ":")
					if strings.HasPrefix(f, "nft") && strings.HasSuffix(f, ".service") {
						return strings.TrimSuffix(f, ".service")
					}
				}
			}
		}
	}
	for _, name := range []string{"nft-daemon", "nft-agent", "nft"} {
		if out, err := exec.Command("systemctl", "is-active", name+".service").CombinedOutput(); err == nil && strings.TrimSpace(string(out)) == "active" {
			return name
		}
	}
	return "nft-daemon"
}
