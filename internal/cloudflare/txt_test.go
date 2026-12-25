package cloudflare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Fake in-memory CF DNS store for TXT record tests (ACME DNS-01).
type fakeCFStore struct {
	mu   sync.Mutex
	recs []DNSRecord
	seq  int
}

func (f *fakeCFStore) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/dns_records"):
			typ := r.URL.Query().Get("type")
			name := r.URL.Query().Get("name")
			var out []DNSRecord
			for _, rec := range f.recs {
				if typ != "" && rec.Type != typ {
					continue
				}
				if name != "" && !dnsNamesEqual(rec.Name, name) {
					continue
				}
				out = append(out, rec)
			}
			if out == nil {
				out = []DNSRecord{}
			}
			writeCF(w, true, out)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/dns_records"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.seq++
			rec := DNSRecord{
				ID:      "rec" + strings.Repeat("x", f.seq),
				Type:    body["type"].(string),
				Name:    body["name"].(string),
				Content: body["content"].(string),
			}
			if ttl, ok := body["ttl"].(float64); ok {
				rec.TTL = int(ttl)
			}
			f.recs = append(f.recs, rec)
			writeCF(w, true, rec)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/dns_records/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			for i := range f.recs {
				if f.recs[i].ID == id {
					f.recs[i].Content = body["content"].(string)
					writeCF(w, true, f.recs[i])
					return
				}
			}
			writeCF(w, false, nil)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/dns_records/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			kept := f.recs[:0]
			for _, rec := range f.recs {
				if rec.ID != id {
					kept = append(kept, rec)
				}
			}
			f.recs = kept
			writeCF(w, true, DNSRecord{ID: id})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			writeCF(w, false, nil)
		}
	}
}

func TestTXTRecordLifecycle(t *testing.T) {
	store := &fakeCFStore{}
	srv := httptest.NewServer(store.handler(t))
	defer srv.Close()
	c := &Client{Token: "tok", BaseURL: srv.URL, HTTPClient: srv.Client()}
	ctx := context.Background()

	rec, err := c.UpsertTXTRecord(ctx, "zone1", "_acme-challenge.gw.example.com", "tok-value-1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Content != "tok-value-1" || rec.TTL != 60 {
		t.Fatalf("created = %+v", rec)
	}
	// Idempotent re-upsert with the same value; update with a new one.
	if _, err := c.UpsertTXTRecord(ctx, "zone1", "_acme-challenge.gw.example.com", "tok-value-1"); err != nil {
		t.Fatal(err)
	}
	if len(store.recs) != 1 {
		t.Fatalf("same-value upsert duplicated: %d records", len(store.recs))
	}
	if _, err := c.UpsertTXTRecord(ctx, "zone1", "_acme-challenge.gw.example.com", "tok-value-2"); err != nil {
		t.Fatal(err)
	}
	got, err := c.ListRecordsByName(ctx, "zone1", "TXT", "_acme-challenge.gw.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Content != "tok-value-2" {
		t.Fatalf("after update = %+v", got)
	}
	if err := c.DeleteTXTRecords(ctx, "zone1", "_acme-challenge.gw.example.com"); err != nil {
		t.Fatal(err)
	}
	got, err = c.ListRecordsByName(ctx, "zone1", "TXT", "_acme-challenge.gw.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("after delete = %+v", got)
	}
}
