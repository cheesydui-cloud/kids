package server

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const po0FWSettingKey = "po0_fw_tokens"

// po0FWModuleKeySetting unlocks the phone module and router script. It is not
// the firewall credential. The credential stays out of logs and audit payloads.
const po0FWModuleKeySetting = "po0_fw_module_key"

// po0FWTokenRe matches one firewall credential, optionally pinned to a slot.
var po0FWTokenRe = regexp.MustCompile(`pgnfw_[A-Za-z0-9_-]+(?:@[0-9]+)?`)

var po0FWBareAt = regexp.MustCompile(`pgnfw_[A-Za-z0-9_-]+@([^0-9]|$)`)

// po0FWEntry is the public view of one machine's credential. The token never
// leaves the database; Name is how several Po0 machines are told apart.
type po0FWEntry struct {
	Name     string `json:"name"`
	Prefix   string `json:"prefix"`
	Slot     *int   `json:"slot,omitempty"`
	InModule bool   `json:"in_module"`
}

// po0FWItem is one row from the settings form. An empty token keeps the
// credential previously stored under KeepName.
type po0FWItem struct {
	Name     string `json:"name"`
	Token    string `json:"token"`
	KeepName string `json:"keep_name"`
	// InModule is nil when an older client omits the checkbox. Nil means
	// "phone module" for an unpinned credential and "router only" when pinned.
	InModule *bool `json:"in_module"`
}

type po0FWStoredItem struct {
	Name     string `json:"name"`
	Token    string `json:"token"`
	InModule bool   `json:"in_module"`
}

type po0FWStoredRaw struct {
	Name     string `json:"name"`
	Token    string `json:"token"`
	InModule *bool  `json:"in_module"`
}

func normalizePo0FWTokens(raw string) (string, []po0FWEntry, error) {
	items, err := extractPo0FWTokens(raw)
	if err != nil || len(items) == 0 {
		return "", nil, err
	}
	stored := make([]string, len(items))
	entries := make([]po0FWEntry, len(items))
	for i, it := range items {
		stored[i] = it.Token
		entries[i] = entryFromStored(it)
	}
	return strings.Join(stored, ","), entries, nil
}

func extractPo0FWTokens(raw string) ([]po0FWStoredItem, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if po0FWBareAt.MatchString(raw) {
		return nil, errors.New("槽位号须是数字，例如 pgnfw_…@0")
	}
	matches := po0FWTokenRe.FindAllString(raw, -1)
	if len(matches) == 0 {
		return nil, errors.New("加白凭证须以 pgnfw_ 开头")
	}
	if len(matches) > 8 {
		return nil, errors.New("加白凭证最多 8 条")
	}
	seen := map[string]string{}
	var items []po0FWStoredItem
	for _, m := range matches {
		tok, slot, err := splitPo0FWToken(m)
		if err != nil {
			return nil, err
		}
		if prev, ok := seen[tok]; ok {
			if prev != slot {
				return nil, errors.New("同一条加白凭证不能钉两个槽位")
			}
			continue
		}
		seen[tok] = slot
		item := tok
		if slot != "" {
			item = tok + "@" + slot
		}
		items = append(items, po0FWStoredItem{Token: item})
	}
	return items, nil
}

func splitPo0FWToken(entry string) (tok, slot string, err error) {
	tok = entry
	if i := strings.LastIndex(entry, "@"); i >= 0 {
		tok = entry[:i]
		slot = entry[i+1:]
	}
	if !strings.HasPrefix(tok, "pgnfw_") || len(tok) <= len("pgnfw_") {
		return "", "", errors.New("加白凭证须以 pgnfw_ 开头")
	}
	if strings.ContainsAny(tok, " \t\r\n/\\?#") {
		return "", "", errors.New("加白凭证含非法字符")
	}
	if slot == "" {
		return tok, "", nil
	}
	n, convErr := strconv.Atoi(slot)
	if convErr != nil || n < 0 || n > 15 {
		return "", "", errors.New("槽位号须在 0 到 15 之间")
	}
	return tok, strconv.Itoa(n), nil
}

func entryFromStored(it po0FWStoredItem) po0FWEntry {
	tok, slot, _ := splitPo0FWToken(it.Token)
	entry := po0FWEntry{Name: it.Name}
	_, entry.Prefix = maskedSecret(tok)
	if slot != "" {
		n, _ := strconv.Atoi(slot)
		entry.Slot = &n
	}
	entry.InModule = it.InModule
	return entry
}

// defaultPo0FWInModule keeps a pinned home credential off the phone. A phone
// that posts a pinned slot would replace the home address.
func defaultPo0FWInModule(token string) bool {
	_, slot, err := splitPo0FWToken(token)
	return err == nil && slot == ""
}

func resolvePo0FWInModule(token string, explicit *bool) bool {
	if explicit != nil {
		return *explicit
	}
	return defaultPo0FWInModule(token)
}

func parsePo0FWStored(raw string) []po0FWStoredItem {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "[") {
		var rawItems []po0FWStoredRaw
		if err := json.Unmarshal([]byte(raw), &rawItems); err != nil {
			return nil
		}
		items := make([]po0FWStoredItem, 0, len(rawItems))
		for _, it := range rawItems {
			items = append(items, po0FWStoredItem{
				Name:     it.Name,
				Token:    it.Token,
				InModule: resolvePo0FWInModule(it.Token, it.InModule),
			})
		}
		return items
	}
	items, err := extractPo0FWTokens(raw)
	if err != nil {
		return nil
	}
	for i := range items {
		if items[i].Name == "" {
			items[i].Name = unnamedPo0FW(i + 1)
		}
		items[i].InModule = defaultPo0FWInModule(items[i].Token)
	}
	return items
}

func unnamedPo0FW(n int) string {
	if n <= 1 {
		return "未命名"
	}
	return "未命名" + strconv.Itoa(n)
}

func po0FWEntriesFromStored(raw string) []po0FWEntry {
	items := parsePo0FWStored(raw)
	if len(items) == 0 {
		return nil
	}
	out := make([]po0FWEntry, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.Token) == "" {
			continue
		}
		out = append(out, entryFromStored(it))
	}
	return out
}

func mergePo0FW(existing []po0FWStoredItem, inputs []po0FWItem) (string, []po0FWEntry, error) {
	if len(inputs) > 8 {
		return "", nil, errors.New("加白凭证最多 8 条")
	}
	byName := map[string]po0FWStoredItem{}
	for _, it := range existing {
		byName[it.Name] = it
	}
	usedKeep := map[string]bool{}
	var stored []po0FWStoredItem
	names := map[string]bool{}
	for _, in := range inputs {
		name, err := normalizePo0FWName(in.Name)
		if err != nil {
			return "", nil, err
		}
		if names[name] {
			return "", nil, errors.New("机器名不能重复：" + name)
		}
		names[name] = true
		token := strings.TrimSpace(in.Token)
		if token == "" {
			keep := strings.TrimSpace(in.KeepName)
			if keep == "" {
				return "", nil, errors.New("请填写「" + name + "」的加白凭证")
			}
			if usedKeep[keep] {
				return "", nil, errors.New("同一条已保存凭证不能分给两台机器")
			}
			prev, ok := byName[keep]
			if !ok || strings.TrimSpace(prev.Token) == "" {
				return "", nil, errors.New("「" + name + "」没有可保留的凭证，请重新粘贴")
			}
			usedKeep[keep] = true
			stored = append(stored, po0FWStoredItem{
				Name:     name,
				Token:    prev.Token,
				InModule: resolvePo0FWInModule(prev.Token, in.InModule),
			})
			continue
		}
		extracted, err := extractPo0FWTokens(token)
		if err != nil {
			return "", nil, err
		}
		if len(extracted) != 1 {
			return "", nil, errors.New("一台机器只填一条凭证，多台请分行")
		}
		stored = append(stored, po0FWStoredItem{
			Name:     name,
			Token:    extracted[0].Token,
			InModule: resolvePo0FWInModule(extracted[0].Token, in.InModule),
		})
	}
	if len(stored) == 0 {
		return "", nil, nil
	}
	b, err := json.Marshal(stored)
	if err != nil {
		return "", nil, err
	}
	entries := make([]po0FWEntry, len(stored))
	for i, it := range stored {
		entries[i] = entryFromStored(it)
	}
	return string(b), entries, nil
}

func normalizePo0FWName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("请填写机器名，用来区分每台 Po0")
	}
	if utf8.RuneCountInString(name) > 32 {
		return "", errors.New("机器名最多 32 个字")
	}
	if strings.ContainsAny(name, "\r\n\t") {
		return "", errors.New("机器名不能换行")
	}
	return name, nil
}
