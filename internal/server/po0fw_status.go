package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"nft/internal/db"
)

// Status reads never post /add. A post would record this panel's address.
const po0FWStatusTimeout = 15 * time.Second

var (
	po0FWStatusBase   = "https://124.221.69.228"
	po0FWStatusClient = &http.Client{
		Timeout: po0FWStatusTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
)

type po0FWWhitelistEntry struct {
	IP    string `json:"ip"`
	Slot  *int   `json:"slot"`
	Place string `json:"place,omitempty"`
}

type po0FWWhitelistMachine struct {
	Name    string                `json:"name"`
	Enabled bool                  `json:"enabled"`
	Limit   *int                  `json:"limit"`
	Count   int                   `json:"count"`
	Entries []po0FWWhitelistEntry `json:"entries"`
	Error   string                `json:"error,omitempty"`
}

func po0FWStatusRequestURL(base, token string) (string, error) {
	tok, _, err := splitPo0FWToken(token)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("status base")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/firewall/" + url.PathEscape(tok)
	u.RawQuery = ""
	u.Fragment = ""
	if strings.Contains(u.Path, "/add") {
		return "", errors.New("status path")
	}
	return u.String(), nil
}

func parsePo0FWLimit(raw json.RawMessage) *int {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
		return nil
	}
	return &n
}

func parsePo0FWSlot(raw json.RawMessage) *int {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
		return nil
	}
	return &n
}

func parsePo0FWWhitelist(raw json.RawMessage) []po0FWWhitelistEntry {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return []po0FWWhitelistEntry{}
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return []po0FWWhitelistEntry{}
	}
	out := make([]po0FWWhitelistEntry, 0, len(arr))
	for _, item := range arr {
		var obj struct {
			IP   string          `json:"ip"`
			Slot json.RawMessage `json:"slot"`
		}
		if err := json.Unmarshal(item, &obj); err != nil {
			continue
		}
		ip := strings.TrimSpace(obj.IP)
		if ip == "" {
			continue
		}
		out = append(out, po0FWWhitelistEntry{
			IP:    ip,
			Slot:  parsePo0FWSlot(obj.Slot),
			Place: po0FWPlaceLookup(ip),
		})
	}
	return out
}

func sortPo0FWWhitelist(entries []po0FWWhitelistEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i].Slot, entries[j].Slot
		if a == nil {
			return false
		}
		if b == nil {
			return true
		}
		return *a < *b
	})
}

func parsePo0FWStatus(body []byte) (bool, *int, []po0FWWhitelistEntry, error) {
	var raw struct {
		Enabled   bool            `json:"enabled"`
		Limit     json.RawMessage `json:"limit"`
		Whitelist json.RawMessage `json:"whitelist"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return false, nil, nil, err
	}
	entries := parsePo0FWWhitelist(raw.Whitelist)
	sortPo0FWWhitelist(entries)
	return raw.Enabled, parsePo0FWLimit(raw.Limit), entries, nil
}

func po0FWWhitelistReadError(err error) string {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	if errors.As(err, &syn) || errors.As(err, &typ) {
		return "返回内容无法识别"
	}
	msg := err.Error()
	if strings.HasPrefix(msg, "http ") {
		code := strings.TrimPrefix(msg, "http ")
		if code != "" && strings.Trim(code, "0123456789") == "" {
			return "读取失败（HTTP " + code + "）"
		}
	}
	return "读取失败"
}

func fetchPo0FWStatus(ctx context.Context, client *http.Client, base, token string) (bool, *int, []po0FWWhitelistEntry, error) {
	u, err := po0FWStatusRequestURL(base, token)
	if err != nil {
		return false, nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, nil, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return false, nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return false, nil, nil, fmt.Errorf("http %d", resp.StatusCode)
	}
	return parsePo0FWStatus(body)
}

func loadPo0FWWhitelistMachine(ctx context.Context, name, token string) po0FWWhitelistMachine {
	m := po0FWWhitelistMachine{Name: name, Entries: []po0FWWhitelistEntry{}}
	enabled, limit, entries, err := fetchPo0FWStatus(ctx, po0FWStatusClient, po0FWStatusBase, token)
	if err != nil {
		m.Error = po0FWWhitelistReadError(err)
		log.Printf("po0 whitelist: %s read failed", name)
		return m
	}
	m.Enabled = enabled
	m.Limit = limit
	if entries != nil {
		m.Entries = entries
	}
	m.Count = len(m.Entries)
	return m
}

func (s *Server) apiPo0FWWhitelist(w http.ResponseWriter, r *http.Request) {
	raw, err := db.GetSettingSecret(s.DB, po0FWSettingKey)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "读取失败")
		return
	}
	items := parsePo0FWStored(raw)
	machines := make([]po0FWWhitelistMachine, len(items))
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i, it := range items {
		if strings.TrimSpace(it.Token) == "" {
			machines[i] = po0FWWhitelistMachine{Name: it.Name, Entries: []po0FWWhitelistEntry{}, Error: "读取失败"}
			continue
		}
		wg.Add(1)
		go func(i int, it po0FWStoredItem) {
			defer wg.Done()
			machines[i] = loadPo0FWWhitelistMachine(ctx, it.Name, it.Token)
		}(i, it)
	}
	wg.Wait()
	jsonOK(w, map[string]any{"machines": machines})
}
