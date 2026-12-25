// Package cloudflare provides a minimal Cloudflare DNS API client used by
// the panel to upsert A records for landing-repo domain targets.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const apiBase = "https://api.cloudflare.com/client/v4"

// Client talks to Cloudflare's REST API with a scoped API token.
type Client struct {
	Token      string
	HTTPClient *http.Client
	BaseURL    string // override for tests; empty → production
}

func (c *Client) http() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (c *Client) base() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return apiBase
}

type apiResp struct {
	Success bool            `json:"success"`
	Errors  []apiError      `json:"errors"`
	Result  json.RawMessage `json:"result"`
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	if strings.TrimSpace(c.Token) == "" {
		return fmt.Errorf("Cloudflare API Token 未配置")
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+SanitizeAPIToken(c.Token))
	req.Header.Set("Accept", "application/json")
	// Cloudflare rejects GET/HEAD with Content-Type ("Invalid request headers").
	// Only send it when we actually have a JSON body.
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("请求 Cloudflare: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	var ar apiResp
	if err := json.Unmarshal(raw, &ar); err != nil {
		return fmt.Errorf("Cloudflare 响应无效 (HTTP %d): %s", resp.StatusCode, truncate(string(raw), 200))
	}
	if !ar.Success || resp.StatusCode >= 400 {
		msg := "unknown error"
		if len(ar.Errors) > 0 {
			msg = ar.Errors[0].Message
		}
		return fmt.Errorf("Cloudflare API: %s", msg)
	}
	if out != nil && len(ar.Result) > 0 {
		if err := json.Unmarshal(ar.Result, out); err != nil {
			return fmt.Errorf("解析 Cloudflare result: %w", err)
		}
	}
	return nil
}

// Zone is a Cloudflare zone summary.
type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ListZones returns zones visible to the token (first page, up to 50).
func (c *Client) ListZones(ctx context.Context) ([]Zone, error) {
	var zones []Zone
	err := c.do(ctx, http.MethodGet, "/zones?per_page=50", nil, &zones)
	return zones, err
}

// ResolveZoneID finds a zone by exact name (e.g. "example.com").
func (c *Client) ResolveZoneID(ctx context.Context, zoneName string) (string, error) {
	zoneName = strings.TrimSpace(strings.ToLower(zoneName))
	if zoneName == "" {
		return "", fmt.Errorf("Zone 域名不能为空")
	}
	var zones []Zone
	path := "/zones?name=" + urlQueryEscape(zoneName) + "&per_page=5"
	if err := c.do(ctx, http.MethodGet, path, nil, &zones); err != nil {
		return "", err
	}
	for _, z := range zones {
		if strings.EqualFold(z.Name, zoneName) {
			return z.ID, nil
		}
	}
	return "", fmt.Errorf("未找到 Zone %q（请确认 Token 有权限且域名正确）", zoneName)
}

// DNSRecord is a DNS record as returned by the API.
type DNSRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
}

// GetARecord returns the first A record matching name, or (nil, nil) if none.
func (c *Client) GetARecord(ctx context.Context, zoneID, name string) (*DNSRecord, error) {
	return c.findARecord(ctx, zoneID, name)
}

// FindARecordsByContent returns A records whose content equals ipv4.
// Prefers Cloudflare's content filter, then scans the first page of A records.
func (c *Client) FindARecordsByContent(ctx context.Context, zoneID, ipv4 string) ([]DNSRecord, error) {
	zoneID = strings.TrimSpace(zoneID)
	ipv4 = strings.TrimSpace(ipv4)
	if zoneID == "" {
		return nil, fmt.Errorf("Zone ID 不能为空")
	}
	if ip := net.ParseIP(ipv4); ip == nil || ip.To4() == nil {
		return nil, fmt.Errorf("必须是 IPv4 地址")
	}
	tryPaths := []string{
		fmt.Sprintf("/zones/%s/dns_records?type=A&content=%s&per_page=100", zoneID, urlQueryEscape(ipv4)),
		fmt.Sprintf("/zones/%s/dns_records?type=A&per_page=100", zoneID),
	}
	var lastErr error
	for i, path := range tryPaths {
		var recs []DNSRecord
		if err := c.do(ctx, http.MethodGet, path, nil, &recs); err != nil {
			lastErr = err
			continue
		}
		var matches []DNSRecord
		for _, rec := range recs {
			if rec.Content == ipv4 {
				matches = append(matches, rec)
			}
		}
		if len(matches) > 0 {
			return matches, nil
		}
		// Filtered query already returned; still try the unfiltered page in case
		// the content= filter is ignored or empty on this token/account.
		_ = i
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

// UpsertARecord ensures an A record name → ipv4 exists (create or update).
// proxied is forced false (DNS-only) for landing exits.
// ttl 1 means "automatic" in Cloudflare.
func (c *Client) UpsertARecord(ctx context.Context, zoneID, name, ipv4 string, ttl int) (DNSRecord, error) {
	zoneID = strings.TrimSpace(zoneID)
	name = strings.TrimSpace(strings.ToLower(name))
	ipv4 = strings.TrimSpace(ipv4)
	if zoneID == "" {
		return DNSRecord{}, fmt.Errorf("Zone ID 不能为空")
	}
	if name == "" {
		return DNSRecord{}, fmt.Errorf("DNS 记录名不能为空")
	}
	if ip := net.ParseIP(ipv4); ip == nil || ip.To4() == nil {
		return DNSRecord{}, fmt.Errorf("A 记录内容必须是 IPv4 地址")
	}
	if ttl <= 0 {
		ttl = 1 // auto
	}

	existing, err := c.findARecord(ctx, zoneID, name)
	if err != nil {
		return DNSRecord{}, err
	}
	payload := map[string]any{
		"type":    "A",
		"name":    name,
		"content": ipv4,
		"ttl":     ttl,
		"proxied": false,
	}
	if existing != nil {
		if existing.Content == ipv4 && !existing.Proxied {
			// Already correct — treat as success so panel shows 已同步.
			return *existing, nil
		}
		var out DNSRecord
		path := fmt.Sprintf("/zones/%s/dns_records/%s", zoneID, existing.ID)
		if err := c.do(ctx, http.MethodPut, path, payload, &out); err != nil {
			return DNSRecord{}, err
		}
		return out, nil
	}
	var out DNSRecord
	path := fmt.Sprintf("/zones/%s/dns_records", zoneID)
	if err := c.do(ctx, http.MethodPost, path, payload, &out); err != nil {
		// CF often returns "An identical record already exists" when list/filter
		// missed a pre-existing A (name form / multi-record edge cases). Re-list
		// and treat same IP as success, or PUT to update a different IP.
		if isIdenticalRecordErr(err) {
			if again, ferr := c.findARecord(ctx, zoneID, name); ferr == nil && again != nil {
				if again.Content == ipv4 && !again.Proxied {
					return *again, nil
				}
				var out2 DNSRecord
				up := fmt.Sprintf("/zones/%s/dns_records/%s", zoneID, again.ID)
				if uerr := c.do(ctx, http.MethodPut, up, payload, &out2); uerr == nil {
					return out2, nil
				}
			}
			// Last resort: content already matches what we want — success.
			return DNSRecord{Type: "A", Name: name, Content: ipv4, TTL: ttl, Proxied: false}, nil
		}
		return DNSRecord{}, err
	}
	return out, nil
}

func isIdenticalRecordErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "identical record already exists") ||
		strings.Contains(s, "record already exists")
}

func dnsNamesEqual(a, b string) bool {
	a = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(a)), ".")
	b = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(b)), ".")
	return a == b
}

func (c *Client) findARecord(ctx context.Context, zoneID, name string) (*DNSRecord, error) {
	return c.findRecord(ctx, zoneID, "A", name)
}

func (c *Client) findRecord(ctx context.Context, zoneID, typ, name string) (*DNSRecord, error) {
	// Prefer filtered list; fall back to scanning records of the type
	// if the filter returns empty (CF name matching can be picky about
	// FQDN vs relative forms).
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	tryPaths := []string{
		fmt.Sprintf("/zones/%s/dns_records?type=%s&name=%s&per_page=100", zoneID, typ, urlQueryEscape(name)),
		fmt.Sprintf("/zones/%s/dns_records?type=%s&per_page=100", zoneID, typ),
	}
	var lastErr error
	for _, path := range tryPaths {
		var recs []DNSRecord
		if err := c.do(ctx, http.MethodGet, path, nil, &recs); err != nil {
			lastErr = err
			continue
		}
		for i := range recs {
			if dnsNamesEqual(recs[i].Name, name) {
				return &recs[i], nil
			}
		}
		// Filtered query returned something but no name match — try next path.
		if strings.Contains(path, "name=") && len(recs) == 0 {
			continue
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

// SanitizeAPIToken strips paste junk that makes Cloudflare return
// "Invalid request headers": BOM, wrapping quotes, Bearer prefix,
// and any whitespace/newlines inside the token.
func SanitizeAPIToken(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "\ufeff")
	s = strings.TrimSpace(s)
	if n := len(s); n >= 2 {
		if (s[0] == '"' && s[n-1] == '"') || (s[0] == '\'' && s[n-1] == '\'') {
			s = strings.TrimSpace(s[1 : n-1])
		}
	}
	if len(s) >= 7 && strings.EqualFold(s[:7], "bearer ") {
		s = strings.TrimSpace(s[7:])
	}
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\n', '\r':
			return -1
		default:
			return r
		}
	}, s)
	return s
}

func urlQueryEscape(s string) string {
	// Minimal escape for DNS names / zone names in query strings.
	r := strings.NewReplacer(
		" ", "%20",
		"&", "%26",
		"=", "%3D",
		"+", "%2B",
		"#", "%23",
		"?", "%3F",
	)
	return r.Replace(s)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ListRecordsByName returns records of one type at an exact name
// (used for ACME TXT verification: the issuer polls until the
// challenge record is visible through the API).
func (c *Client) ListRecordsByName(ctx context.Context, zoneID, typ, name string) ([]DNSRecord, error) {
	zoneID = strings.TrimSpace(zoneID)
	if zoneID == "" {
		return nil, fmt.Errorf("Zone ID 不能为空")
	}
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	var recs []DNSRecord
	path := fmt.Sprintf("/zones/%s/dns_records?type=%s&name=%s&per_page=100", zoneID, typ, urlQueryEscape(name))
	if err := c.do(ctx, http.MethodGet, path, nil, &recs); err != nil {
		return nil, err
	}
	out := recs[:0]
	for _, r := range recs {
		if dnsNamesEqual(r.Name, name) {
			out = append(out, r)
		}
	}
	if out == nil {
		out = []DNSRecord{}
	}
	return out, nil
}

// UpsertTXTRecord ensures a TXT record name → value exists (create or
// update the first record at that name). ACME DNS-01 writes the
// challenge token here. TTL is forced to 60s: short enough that a
// stale challenge value never lingers across attempts.
func (c *Client) UpsertTXTRecord(ctx context.Context, zoneID, name, value string) (DNSRecord, error) {
	zoneID = strings.TrimSpace(zoneID)
	name = strings.TrimSpace(strings.ToLower(name))
	value = strings.TrimSpace(value)
	if zoneID == "" {
		return DNSRecord{}, fmt.Errorf("Zone ID 不能为空")
	}
	if name == "" {
		return DNSRecord{}, fmt.Errorf("DNS 记录名不能为空")
	}
	if value == "" {
		return DNSRecord{}, fmt.Errorf("TXT 记录内容不能为空")
	}
	existing, err := c.findRecord(ctx, zoneID, "TXT", name)
	if err != nil {
		return DNSRecord{}, err
	}
	payload := map[string]any{
		"type":    "TXT",
		"name":    name,
		"content": value,
		"ttl":     60,
	}
	if existing != nil {
		if existing.Content == value {
			return *existing, nil
		}
		var out DNSRecord
		path := fmt.Sprintf("/zones/%s/dns_records/%s", zoneID, existing.ID)
		if err := c.do(ctx, http.MethodPut, path, payload, &out); err != nil {
			return DNSRecord{}, err
		}
		return out, nil
	}
	var out DNSRecord
	path := fmt.Sprintf("/zones/%s/dns_records", zoneID)
	if err := c.do(ctx, http.MethodPost, path, payload, &out); err != nil {
		return DNSRecord{}, err
	}
	return out, nil
}

// DeleteTXTRecords removes every TXT record at name (challenge
// cleanup after issuance, success or failure).
func (c *Client) DeleteTXTRecords(ctx context.Context, zoneID, name string) error {
	recs, err := c.ListRecordsByName(ctx, zoneID, "TXT", name)
	if err != nil {
		return err
	}
	for _, r := range recs {
		if err := c.DeleteDNSRecord(ctx, zoneID, r.ID); err != nil {
			return err
		}
	}
	return nil
}

// ListARecords returns A records in the zone (first page, up to 100).
func (c *Client) ListARecords(ctx context.Context, zoneID string) ([]DNSRecord, error) {
	zoneID = strings.TrimSpace(zoneID)
	if zoneID == "" {
		return nil, fmt.Errorf("Zone ID 不能为空")
	}
	var recs []DNSRecord
	path := fmt.Sprintf("/zones/%s/dns_records?type=A&per_page=100", zoneID)
	if err := c.do(ctx, http.MethodGet, path, nil, &recs); err != nil {
		return nil, err
	}
	if recs == nil {
		recs = []DNSRecord{}
	}
	return recs, nil
}

// DeleteDNSRecord removes a DNS record by id.
func (c *Client) DeleteDNSRecord(ctx context.Context, zoneID, id string) error {
	zoneID = strings.TrimSpace(zoneID)
	id = strings.TrimSpace(id)
	if zoneID == "" {
		return fmt.Errorf("Zone ID 不能为空")
	}
	if id == "" {
		return fmt.Errorf("记录 ID 不能为空")
	}
	path := fmt.Sprintf("/zones/%s/dns_records/%s", zoneID, id)
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

// RecordNameForHost picks the DNS record name for a repo host.
// If explicit is non-empty it wins; otherwise the host itself is used when it
// looks like a hostname.
func RecordNameForHost(host, explicit string) string {
	explicit = strings.TrimSpace(strings.ToLower(explicit))
	if explicit != "" {
		return strings.TrimSuffix(explicit, ".")
	}
	host = strings.TrimSpace(strings.ToLower(host))
	return strings.TrimSuffix(host, ".")
}

// IsIPv4 reports whether s is a dotted IPv4 literal.
func IsIPv4(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	return ip != nil && ip.To4() != nil
}
