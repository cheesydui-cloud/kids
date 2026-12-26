package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// seedTestArtifact installs a fake agent artifact with a truthful SHA,
// following the pattern of TestServeBinarySupportsRange.
func seedTestArtifact(t *testing.T, data []byte) *agentArtifact {
	t.Helper()
	sum := sha256.Sum256(data)
	art := &agentArtifact{Version: serverVersion(), SHA: hex.EncodeToString(sum[:]), Data: data}
	agentArtMu.Lock()
	agentArtCache = art
	agentArtByArch["amd64"] = art
	agentArtMu.Unlock()
	t.Cleanup(func() {
		agentArtMu.Lock()
		agentArtCache = nil
		agentArtByArch = map[string]*agentArtifact{}
		agentArtMu.Unlock()
	})
	return art
}

func TestServeBinaryGzVariant(t *testing.T) {
	// Compressible payload so the gz form is meaningfully smaller.
	data := bytes.Repeat([]byte("nft-agent-binary-"), 4096)
	art := seedTestArtifact(t, data)

	req := httptest.NewRequest("GET", "/v1/binary?arch=amd64&gz=1", nil)
	rec := httptest.NewRecorder()
	(&Server{}).serveBinary(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body=%s", rec.Code, rec.Body.String())
	}
	gzBody := rec.Body.Bytes()
	if len(gzBody) >= len(data) {
		t.Fatalf("gz body %d bytes not smaller than raw %d", len(gzBody), len(data))
	}
	// X-SHA256 hashes the bytes on the wire (the gz form)…
	gzSum := sha256.Sum256(gzBody)
	if got := rec.Header().Get("X-SHA256"); got != hex.EncodeToString(gzSum[:]) {
		t.Fatalf("X-SHA256=%q, want gz sha %q", got, hex.EncodeToString(gzSum[:]))
	}
	// …and X-Raw-SHA256 hashes the raw binary.
	if got := rec.Header().Get("X-Raw-SHA256"); got != art.SHA {
		t.Fatalf("X-Raw-SHA256=%q, want %q", got, art.SHA)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gzBody))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if !bytes.Equal(raw, data) {
		t.Fatalf("gunzipped body does not match raw binary (%d vs %d bytes)", len(raw), len(data))
	}
}

func TestServeBinaryGzSupportsRange(t *testing.T) {
	data := bytes.Repeat([]byte("range-gz-"), 2048)
	art := seedTestArtifact(t, data)
	gzData, gzSHA, err := art.gzipped()
	if err != nil {
		t.Fatalf("gzipped: %v", err)
	}

	req := httptest.NewRequest("GET", "/v1/binary?arch=amd64&gz=1", nil)
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	(&Server{}).serveBinary(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status %d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(gzData[2:6]) {
		t.Fatalf("range body=%q, want gz bytes 2-5", rec.Body.String())
	}
	if rec.Header().Get("X-SHA256") != gzSHA {
		t.Fatalf("range response lost gz sha header")
	}
	if rec.Header().Get("X-Raw-SHA256") != art.SHA {
		t.Fatalf("range response lost raw sha header")
	}
}

func TestServeBinaryRawUnchanged(t *testing.T) {
	data := []byte("0123456789")
	art := seedTestArtifact(t, data)

	req := httptest.NewRequest("GET", "/v1/binary?arch=amd64", nil)
	rec := httptest.NewRecorder()
	(&Server{}).serveBinary(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if rec.Body.String() != string(data) {
		t.Fatalf("raw body=%q", rec.Body.String())
	}
	if rec.Header().Get("X-SHA256") != art.SHA {
		t.Fatalf("raw X-SHA256=%q, want %q", rec.Header().Get("X-SHA256"), art.SHA)
	}
	if got := rec.Header().Get("X-Raw-SHA256"); got != "" {
		t.Fatalf("raw response must not carry X-Raw-SHA256, got %q", got)
	}
}
