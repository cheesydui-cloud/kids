package daemon

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"nft/internal/wsproto"
)

func TestUpgradeBinaryFromData(t *testing.T) {
	payload := []byte("hello-binary")
	sum := sha256.Sum256(payload)
	good := wsproto.Upgrade{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(payload)), Data: payload}
	got, err := upgradeBinary(good)
	if err != nil {
		t.Fatalf("good data: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("got %q, want %q", got, payload)
	}

	bad := wsproto.Upgrade{SHA256: "deadbeef", Size: int64(len(payload)), Data: payload}
	if _, err := upgradeBinary(bad); err == nil {
		t.Fatal("sha mismatch should error")
	}
}

func TestDownloadBinaryResumesAfterShortBody(t *testing.T) {
	payload := []byte("0123456789abcdefghij")
	sum := sha256.Sum256(payload)
	sha := hex.EncodeToString(sum[:])
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Write(payload[:8])
			return
		}
		if rng != "bytes=8-" {
			http.Error(w, "bad range "+rng, 400)
			return
		}
		w.Header().Set("Content-Range", "bytes 8-19/20")
		w.WriteHeader(http.StatusPartialContent)
		w.Write(payload[8:])
	}))
	defer srv.Close()

	got, err := downloadBinary(wsproto.Upgrade{
		SHA256:     sha,
		Size:       int64(len(payload)),
		DownloadAt: srv.URL,
	})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("got %q", got)
	}
	if hits < 2 {
		t.Fatalf("want at least 2 GETs, got %d", hits)
	}
}

// gzTestServer mimics the v0.25.22 panel /v1/binary?gz=1: it serves the
// gzipped payload with X-SHA256 = gz hash and X-Raw-SHA256 = raw hash.
// With cutFirst set, the first full-body response declares the full
// Content-Length but writes only part of the stream and drops — the
// client must resume the GZ stream with Range.
func gzTestServer(t *testing.T, payload []byte, cutFirst bool, rawSHAOverride string) (*httptest.Server, *int, *bool) {
	t.Helper()
	var gzBuf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
	if _, err := zw.Write(payload); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	gz := gzBuf.Bytes()
	gzSum := sha256.Sum256(gz)
	rawSum := sha256.Sum256(payload)
	rawSHA := hex.EncodeToString(rawSum[:])
	if rawSHAOverride != "" {
		rawSHA = rawSHAOverride
	}
	hits := new(int)
	sawRange := new(bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		if r.URL.Query().Get("gz") != "1" {
			http.Error(w, "want gz=1", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-SHA256", hex.EncodeToString(gzSum[:]))
		w.Header().Set("X-Raw-SHA256", rawSHA)
		w.Header().Set("Accept-Ranges", "bytes")
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
			if cutFirst && *hits == 1 {
				w.Write(gz[:len(gz)*2/5])
				return // short write vs declared length: client sees EOF
			}
			w.Write(gz)
			return
		}
		*sawRange = true
		var start int
		if _, err := fmt.Sscanf(rng, "bytes=%d-", &start); err != nil || start < 0 || start > len(gz) {
			http.Error(w, "bad range "+rng, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(gz)-1, len(gz)))
		w.Header().Set("Content-Length", strconv.Itoa(len(gz)-start))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(gz[start:])
	}))
	t.Cleanup(srv.Close)
	return srv, hits, sawRange
}

func TestDownloadBinaryGzVariantResumes(t *testing.T) {
	payload := bytes.Repeat([]byte("agent-binary-"), 5000)
	sum := sha256.Sum256(payload)
	sha := hex.EncodeToString(sum[:])
	srv, hits, sawRange := gzTestServer(t, payload, true, "")

	got, err := downloadBinary(wsproto.Upgrade{
		SHA256:     sha,
		Size:       int64(len(payload)),
		DownloadAt: srv.URL + "/v1/binary?arch=amd64",
	})
	if err != nil {
		t.Fatalf("gz download: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %d bytes, want the raw payload (%d)", len(got), len(payload))
	}
	if *hits < 2 {
		t.Fatalf("want at least 2 GETs after the cut, got %d", *hits)
	}
	if !*sawRange {
		t.Fatal("resume must send a Range request against the gz stream")
	}
}

func TestDownloadBinaryGzOneShot(t *testing.T) {
	payload := bytes.Repeat([]byte("one-shot-"), 3000)
	sum := sha256.Sum256(payload)
	srv, hits, _ := gzTestServer(t, payload, false, "")

	got, err := downloadBinary(wsproto.Upgrade{
		SHA256:     hex.EncodeToString(sum[:]),
		Size:       int64(len(payload)),
		DownloadAt: srv.URL + "/v1/binary?arch=amd64",
	})
	if err != nil {
		t.Fatalf("gz one-shot: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %d bytes, want %d", len(got), len(payload))
	}
	if *hits != 1 {
		t.Fatalf("want exactly 1 GET, got %d", *hits)
	}
}

func TestDownloadBinaryGzRawSHAMismatchRejected(t *testing.T) {
	payload := bytes.Repeat([]byte("mismatch-"), 1000)
	sum := sha256.Sum256(payload)
	// The panel's X-Raw-SHA256 describes a different binary than the
	// upgrade frame: the daemon must refuse, not gunzip-and-trust.
	srv, hits, _ := gzTestServer(t, payload, false, "0000000000000000000000000000000000000000000000000000000000000000")

	_, err := downloadBinary(wsproto.Upgrade{
		SHA256:     hex.EncodeToString(sum[:]),
		Size:       int64(len(payload)),
		DownloadAt: srv.URL + "/v1/binary?arch=amd64",
	})
	if err == nil {
		t.Fatal("raw sha mismatch between panel and frame must error")
	}
	if *hits != 1 {
		t.Fatalf("mismatch must be rejected on the first response, got %d GETs", *hits)
	}
}

func TestGzVariantURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"https://panel/v1/binary?arch=amd64", "https://panel/v1/binary?arch=amd64&gz=1"},
		{"https://panel/v1/binary", "https://panel/v1/binary?gz=1"},
		{"https://panel/v1/binary?arch=amd64&gz=1", "https://panel/v1/binary?arch=amd64&gz=1"},
	}
	for _, tc := range cases {
		if got := gzVariantURL(tc.in); got != tc.want {
			t.Errorf("gzVariantURL(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

func TestFixUpgradeDownloadURL(t *testing.T) {	cases := []struct{ in, want string }{
		{"", ""},
		{"https://panel/v1/binary", "https://panel/v1/binary"},
		{"http://1.2.3.4:7788/v1/binary", "http://1.2.3.4:7788/v1/binary"},
		{"107.174.202.136:7788/v1/binary", "http://107.174.202.136:7788/v1/binary"},
		{"  panel.example/v1/binary  ", "http://panel.example/v1/binary"},
	}
	for _, tc := range cases {
		if got := fixUpgradeDownloadURL(tc.in); got != tc.want {
			t.Errorf("fixUpgradeDownloadURL(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}
