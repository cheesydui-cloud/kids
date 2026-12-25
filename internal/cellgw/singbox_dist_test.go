package cellgw

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeRelease builds a sing-box release tarball in-memory: a shell
// script standing in for the binary, printing a plausible version.
func fakeRelease(t *testing.T, version string) (archive []byte, sum string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := "#!/bin/sh\necho \"sing-box version " + version + "\"\necho \"Environment: go1.24 linux\"\n"
	name := fmt.Sprintf("sing-box-%s-%s-%s/sing-box", version, runtime.GOOS, runtime.GOARCH)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(h[:])
}

type fakeGH struct {
	archive  []byte
	sum      string
	digestOK bool // when false, the API publishes a wrong digest
	dlCount  atomic.Int32
}

func (f *fakeGH) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/SagerNet/sing-box/releases/tags/", func(w http.ResponseWriter, r *http.Request) {
		version := strings.TrimPrefix(r.URL.Path, "/repos/SagerNet/sing-box/releases/tags/v")
		asset := fmt.Sprintf("sing-box-%s-%s-%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
		digest := f.sum
		if !f.digestOK {
			digest = strings.Repeat("0", 64)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v" + version,
			"assets": []map[string]any{
				{"name": asset, "browser_download_url": "http://" + r.Host + "/dl/" + asset, "digest": "sha256:" + digest},
				{"name": "sing-box-" + version + "-windows-amd64.zip", "browser_download_url": "http://" + r.Host + "/dl/x.zip", "digest": "sha256:" + digest},
			},
		})
	})
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		f.dlCount.Add(1)
		_, _ = w.Write(f.archive)
	})
	return mux
}

func TestDistributorInstallAndCache(t *testing.T) {
	archive, sum := fakeRelease(t, "1.12.0")
	gh := &fakeGH{archive: archive, sum: sum, digestOK: true}
	srv := httptest.NewServer(gh.handler())
	defer srv.Close()

	d := NewSingBoxDistributor(t.TempDir())
	d.APIBase = srv.URL
	path, st := d.Ensure(context.Background(), SingBoxWant{})
	if st.State != "installed" || st.InstalledVersion != "1.12.0" {
		t.Fatalf("first ensure: %+v", st)
	}
	if path == "" {
		t.Fatal("no binary path")
	}
	if got := ProbeSingBoxVersion(path); got != "1.12.0" {
		t.Fatalf("installed binary reports version %q", got)
	}
	// Second ensure: current, no new download.
	path2, st2 := d.Ensure(context.Background(), SingBoxWant{Version: "1.12.0"})
	if st2.State != "current" || path2 != path {
		t.Fatalf("second ensure: %+v", st2)
	}
	if n := gh.dlCount.Load(); n != 1 {
		t.Fatalf("downloads = %d, want 1 (cache hit)", n)
	}
}

func TestDistributorChecksumMismatchDoesNotInstall(t *testing.T) {
	archive, sum := fakeRelease(t, "1.12.0")
	gh := &fakeGH{archive: archive, sum: sum, digestOK: false} // API digest won't match the bytes
	srv := httptest.NewServer(gh.handler())
	defer srv.Close()

	dir := t.TempDir()
	d := NewSingBoxDistributor(dir)
	d.APIBase = srv.URL
	path, st := d.Ensure(context.Background(), SingBoxWant{})
	if st.State != "checksum-mismatch" {
		t.Fatalf("state = %+v, want checksum-mismatch", st)
	}
	if path != "" {
		t.Fatalf("path = %q, want none installed", path)
	}
	if _, err := os.Stat(filepath.Join(dir, "sing-box")); !os.IsNotExist(err) {
		t.Fatalf("binary must not be installed on checksum mismatch (stat err = %v)", err)
	}
}

func TestDistributorPinConflictRefused(t *testing.T) {
	archive, sum := fakeRelease(t, "1.12.0")
	gh := &fakeGH{archive: archive, sum: sum, digestOK: true}
	srv := httptest.NewServer(gh.handler())
	defer srv.Close()

	d := NewSingBoxDistributor(t.TempDir())
	d.APIBase = srv.URL
	_, st := d.Ensure(context.Background(), SingBoxWant{SHA256: strings.Repeat("f", 64)})
	if st.State != "error" || !strings.Contains(st.Error, "不一致") {
		t.Fatalf("pin conflict: %+v", st)
	}
}

func TestDistributorFailedUpdateKeepsOldVersionHonest(t *testing.T) {
	archive, sum := fakeRelease(t, "1.12.0")
	gh := &fakeGH{archive: archive, sum: sum, digestOK: true}
	srv := httptest.NewServer(gh.handler())
	defer srv.Close()

	d := NewSingBoxDistributor(t.TempDir())
	d.APIBase = srv.URL
	oldPath, st := d.Ensure(context.Background(), SingBoxWant{Version: "1.12.0"})
	if st.State != "installed" {
		t.Fatalf("install: %+v", st)
	}
	// The v1.12.1 "release" now serves bytes whose digest won't match.
	gh.digestOK = false
	path, st := d.Ensure(context.Background(), SingBoxWant{Version: "1.12.1"})
	if path != oldPath {
		t.Fatalf("failed update must keep old binary path, got %q want %q", path, oldPath)
	}
	if st.InstalledVersion != "1.12.0" || st.WantVersion != "1.12.1" {
		t.Fatalf("state must label old vs wanted versions honestly: %+v", st)
	}
	if st.State != "checksum-mismatch" && st.State != "error" {
		t.Fatalf("state = %q, want a failure state", st.State)
	}
	if got := ProbeSingBoxVersion(path); got != "1.12.0" {
		t.Fatalf("old binary now reports %q — it must still be 1.12.0", got)
	}
}

func TestParseSingBoxVersion(t *testing.T) {
	out := "sing-box version 1.12.0\n\nEnvironment: go1.24.0 linux/amd64\n"
	if v := ParseSingBoxVersion(out); v != "1.12.0" {
		t.Fatalf("ParseSingBoxVersion = %q", v)
	}
	if v := ParseSingBoxVersion("garbage"); v != "" {
		t.Fatalf("garbage → %q, want empty", v)
	}
}
