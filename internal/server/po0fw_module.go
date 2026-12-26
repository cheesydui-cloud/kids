package server

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"nft/internal/db"
)

//go:embed po0fw_script.js
var po0FWScriptFS embed.FS

const po0FWInlineTokensLine = `var INLINE_TOKENS = "";`

func po0FWScriptSource() (string, error) {
	b, err := po0FWScriptFS.ReadFile("po0fw_script.js")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func validPo0FWModuleKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, c := range key {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

func newPo0FWModuleKey() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func po0FWKeyOK(stored, got string) bool {
	if !validPo0FWModuleKey(stored) || !validPo0FWModuleKey(got) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(got)) == 1
}

func loadOrCreatePo0FWModuleKey(d *sql.DB, rotate bool) (string, error) {
	if !rotate {
		cur, _ := db.GetSetting(d, po0FWModuleKeySetting)
		if validPo0FWModuleKey(cur) {
			return cur, nil
		}
	}
	key, err := newPo0FWModuleKey()
	if err != nil {
		return "", err
	}
	if err := db.SetSetting(d, po0FWModuleKeySetting, key); err != nil {
		return "", err
	}
	return key, nil
}

func po0FWPhoneItems(items []po0FWStoredItem) []po0FWStoredItem {
	var out []po0FWStoredItem
	for _, it := range items {
		if it.InModule && strings.TrimSpace(it.Token) != "" {
			out = append(out, it)
		}
	}
	return out
}

func po0FWPinnedItems(items []po0FWStoredItem) []po0FWStoredItem {
	var out []po0FWStoredItem
	for _, it := range items {
		_, slot, err := splitPo0FWToken(it.Token)
		if err == nil && slot != "" && strings.TrimSpace(it.Token) != "" {
			out = append(out, it)
		}
	}
	return out
}

func po0FWTokenList(items []po0FWStoredItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Token)
	}
	return out
}

func jsDoubleQuoted(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func fillPo0FWInlineTokens(script string, tokens []string) (string, error) {
	if !strings.Contains(script, po0FWInlineTokensLine) {
		return "", errorsNew("whitelist script missing token slot")
	}
	line := `var INLINE_TOKENS = "` + jsDoubleQuoted(strings.Join(tokens, "|")) + `";`
	return strings.Replace(script, po0FWInlineTokensLine, line, 1), nil
}

func errorsNew(msg string) error { return &po0FWBuildError{msg} }

type po0FWBuildError struct{ msg string }

func (e *po0FWBuildError) Error() string { return e.msg }

func po0FWAssetURLs(base, key string) (moduleURL, scriptURL, hostURL, runURL, openwrtURL string) {
	root := strings.TrimRight(base, "/") + "/po0fw/" + key
	return root + ".srmodule", root + ".js", root + ".host.sh", root + ".run.sh", root + ".openwrt.sh"
}

// po0FWScriptRev is part of the script URL. Shadowrocket caches script-path for a day.
// A new revision makes the next install download the script immediately.
const po0FWScriptRev = "3"

func buildPo0FWModule(scriptURL string, names []string) string {
	desc := "切网时和每 10 分钟，用本机网络直接加白。官方地址不进隧道，全局路由也会直连。点一次安装即可，不用改模块文字。"
	if len(names) > 0 {
		desc = "维护：" + strings.Join(names, "、") + "。" + desc
	}
	scriptURL = scriptURL + "?v=" + po0FWScriptRev
	var b strings.Builder
	b.WriteString("#!name=po0 防火墙自动加白\n")
	b.WriteString("#!desc=" + desc + "\n")
	b.WriteString("#!author=kids\n\n")
	// 全局路由会忽略 [Rule]，也会忽略脚本里的 policy。
	// 错误 310 是请求进了 HTTPS 代理。skip-proxy 让这个 IP 不走代理。
	// bypass-tun 是小火箭的隧道排除，tun-excluded-routes 是同一件事的另一写法。
	// 两条都写上，连接才会从手机自己的网卡出去，防火墙才能看到手机的地址。
	// 覆盖时保留常见局域网段，避免家里设备被送进代理。
	b.WriteString("[General]\n")
	b.WriteString("skip-proxy = 192.168.0.0/16, 10.0.0.0/8, 172.16.0.0/12, localhost, *.local, captive.apple.com, 124.221.69.228, 124.221.69.228/32\n")
	b.WriteString("bypass-tun = 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 255.255.255.255/32, 124.221.69.228/32\n")
	b.WriteString("tun-excluded-routes = 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 255.255.255.255/32, 124.221.69.228/32\n\n")
	b.WriteString("[Rule]\n")
	b.WriteString("IP-CIDR,124.221.69.228/32,DIRECT,no-resolve\n\n")
	b.WriteString("[Script]\n")
	for _, spec := range []struct{ name, kind string }{
		{"po0-fw-cron", `type=cron,cronexpr="*/10 * * * *"`},
		{"po0-fw-event", "type=event,event-name=network-changed"},
	} {
		// 默认一天才重新下载脚本。600 秒后，面板上的新脚本和凭证会自己生效。
		b.WriteString(spec.name + " = " + spec.kind + ",script-path=" + scriptURL + ",script-update-interval=600,timeout=60\n")
	}
	return b.String()
}

func buildPo0FWHostScript(tokens []string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set -eu\n")
	b.WriteString("add() {\n")
	b.WriteString("  tok=$1\n")
	b.WriteString("  slot=\n")
	b.WriteString("  case \"$tok\" in\n")
	b.WriteString("    *@*) slot=${tok#*@}; tok=${tok%@*} ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("  url=\"https://124.221.69.228/api/firewall/${tok}/add\"\n")
	b.WriteString("  if [ -n \"$slot\" ]; then url=\"${url}?slot=${slot}\"; fi\n")
	b.WriteString("  curl -fsS --noproxy '*' --max-time 20 -X POST \"$url\"\n")
	b.WriteString("  printf '\\n'\n")
	b.WriteString("}\n")
	if len(tokens) == 0 {
		b.WriteString("printf '%s\\n' '没有钉槽位的机器'\n")
		return b.String()
	}
	for _, tok := range tokens {
		b.WriteString("add '" + strings.ReplaceAll(tok, "'", "") + "'\n")
	}
	return b.String()
}

// buildPo0FWV2rayNCmd is a Windows one-shot for the machines marked for phones.
// curl.exe avoids the PowerShell curl alias. --noproxy keeps the POST off the
// system proxy so the firewall sees this PC. TUN still needs a direct route
// for the same address, or the packet never leaves the physical NIC.
func buildPo0FWV2rayNCmd(tokens []string) string {
	var b strings.Builder
	for _, raw := range tokens {
		tok, slot, err := splitPo0FWToken(raw)
		if err != nil || tok == "" {
			continue
		}
		u := "https://124.221.69.228/api/firewall/" + tok + "/add"
		if slot != "" {
			u += "?slot=" + slot
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(`curl.exe -fsS --noproxy "*" --max-time 20 -X POST "`)
		b.WriteString(u)
		b.WriteString(`"`)
	}
	return b.String()
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildPo0FWOpenWrt installs a router job that re-fetches the add script.
// The installer itself has no credential. Token edits apply on the next run.
// It must not call logout; the published command is piped to sh.
func buildPo0FWOpenWrt(runURL string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set -eu\n")
	b.WriteString("if ! command -v curl >/dev/null 2>&1; then\n")
	b.WriteString("  if command -v opkg >/dev/null 2>&1; then\n")
	b.WriteString("    opkg update\n")
	b.WriteString("    opkg install curl ca-bundle\n")
	b.WriteString("  fi\n")
	b.WriteString("fi\n")
	b.WriteString("if ! command -v curl >/dev/null 2>&1; then\n")
	b.WriteString("  printf '%s\\n' '需要先安装 curl'\n")
	b.WriteString("else\n")
	b.WriteString("  umask 077\n")
	b.WriteString("  mkdir -p /usr/bin /etc/crontabs /etc/hotplug.d/iface\n")
	b.WriteString("  cat > /usr/bin/po0fw <<'EOF'\n")
	b.WriteString("#!/bin/sh\n")
	b.WriteString("curl -fsSL --max-time 30 " + shellSingleQuote(runURL) + " | sh\n")
	b.WriteString("EOF\n")
	b.WriteString("  chmod 755 /usr/bin/po0fw\n")
	b.WriteString("  touch /etc/crontabs/root\n")
	b.WriteString("  sed -i '\\#/usr/bin/po0fw#d' /etc/crontabs/root\n")
	b.WriteString("  printf '%s\\n' '*/10 * * * * /usr/bin/po0fw >/tmp/po0fw.log 2>&1' >> /etc/crontabs/root\n")
	b.WriteString("  /etc/init.d/cron enable >/dev/null 2>&1 || true\n")
	b.WriteString("  /etc/init.d/cron restart >/dev/null 2>&1 || /etc/init.d/cron start >/dev/null 2>&1 || true\n")
	b.WriteString("  cat > /etc/hotplug.d/iface/99-po0fw <<'EOF'\n")
	b.WriteString("#!/bin/sh\n")
	b.WriteString("run=0\n")
	b.WriteString("case \"$ACTION\" in\n")
	b.WriteString("  ifup) run=1 ;;\n")
	b.WriteString("  ifupdate) [ -n \"${IFUPDATE_ADDRESSES:-}\" ] && run=1 ;;\n")
	b.WriteString("esac\n")
	b.WriteString("if [ \"$run\" = 1 ]; then\n")
	b.WriteString("  case \"$INTERFACE\" in\n")
	b.WriteString("    *6|*6_*) ;;\n")
	b.WriteString("    wan*|wwan*|pppoe*|modem*)\n")
	b.WriteString("      (sleep 5; /usr/bin/po0fw >/tmp/po0fw.log 2>&1) &\n")
	b.WriteString("      ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("fi\n")
	b.WriteString("EOF\n")
	b.WriteString("  chmod 755 /etc/hotplug.d/iface/99-po0fw\n")
	b.WriteString("  /usr/bin/po0fw\n")
	b.WriteString("  printf '%s\\n' 'OpenWrt 加白已装上。日志在 /tmp/po0fw.log'\n")
	b.WriteString("fi\n")
	return b.String()
}

func (s *Server) authorizedPo0FW(r *http.Request) ([]po0FWStoredItem, bool) {
	name := chi.URLParam(r, "name")
	key, _, ok := splitPo0FWAsset(name)
	if !ok || !po0FWKeyOK(mustPo0FWModuleKey(s.DB), key) {
		return nil, false
	}
	raw, _ := db.GetSettingSecret(s.DB, po0FWSettingKey)
	return parsePo0FWStored(raw), true
}

func mustPo0FWModuleKey(d *sql.DB) string {
	cur, _ := db.GetSetting(d, po0FWModuleKeySetting)
	return cur
}

func splitPo0FWAsset(name string) (key, kind string, ok bool) {
	switch {
	case strings.HasSuffix(name, ".srmodule"):
		return strings.TrimSuffix(name, ".srmodule"), "module", true
	case strings.HasSuffix(name, ".openwrt.sh"):
		return strings.TrimSuffix(name, ".openwrt.sh"), "openwrt", true
	case strings.HasSuffix(name, ".host.sh"):
		return strings.TrimSuffix(name, ".host.sh"), "host", true
	case strings.HasSuffix(name, ".run.sh"):
		return strings.TrimSuffix(name, ".run.sh"), "run", true
	case strings.HasSuffix(name, ".js"):
		return strings.TrimSuffix(name, ".js"), "script", true
	default:
		return "", "", false
	}
}

func (s *Server) servePo0FWAsset(w http.ResponseWriter, r *http.Request) {
	items, ok := s.authorizedPo0FW(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, kind, _ := splitPo0FWAsset(chi.URLParam(r, "name"))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	switch kind {
	case "module":
		base := panelBaseURL(s.DB, r)
		key := mustPo0FWModuleKey(s.DB)
		_, scriptURL, _, _, _ := po0FWAssetURLs(base, key)
		names := make([]string, 0)
		for _, it := range po0FWPhoneItems(items) {
			names = append(names, it.Name)
		}
		body := buildPo0FWModule(scriptURL, names)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(body))
	case "script":
		src, err := po0FWScriptSource()
		if err != nil {
			http.Error(w, "script unavailable", http.StatusInternalServerError)
			return
		}
		body, err := fillPo0FWInlineTokens(src, po0FWTokenList(po0FWPhoneItems(items)))
		if err != nil {
			http.Error(w, "script unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = w.Write([]byte(body))
	case "host":
		body := buildPo0FWHostScript(po0FWTokenList(po0FWPinnedItems(items)))
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		_, _ = w.Write([]byte(body))
	case "run":
		body := buildPo0FWHostScript(po0FWTokenList(items))
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		_, _ = w.Write([]byte(body))
	case "openwrt":
		base := panelBaseURL(s.DB, r)
		key := mustPo0FWModuleKey(s.DB)
		_, _, _, runURL, _ := po0FWAssetURLs(base, key)
		body := buildPo0FWOpenWrt(runURL)
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		_, _ = w.Write([]byte(body))
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) apiIssuePo0FWModule(w http.ResponseWriter, r *http.Request) {
	u := userFromCtx(r.Context())
	var body struct {
		Rotate     bool `json:"rotate"`
		ClashCopy  bool `json:"clash_copy"`
		V2rayNCopy bool `json:"v2rayn_copy"`
	}
	if err := decodeJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	raw, _ := db.GetSettingSecret(s.DB, po0FWSettingKey)
	items := parsePo0FWStored(raw)
	phone := po0FWPhoneItems(items)
	pinned := po0FWPinnedItems(items)
	if len(items) == 0 {
		jsonErr(w, http.StatusBadRequest, "请先保存至少一台 Po0 的加白凭证")
		return
	}
	key, err := loadOrCreatePo0FWModuleKey(s.DB, body.Rotate)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "生成模块链接失败")
		return
	}
	base := panelBaseURL(s.DB, r)
	if base == "" {
		jsonErr(w, http.StatusBadRequest, "请先在面板页填写面板地址，手机要能打开这个地址")
		return
	}
	moduleURL, _, hostURL, _, openwrtURL := po0FWAssetURLs(base, key)
	// 小火箭会按完整 URL 缓存模块。版本号变了才会重新下载，旧模块里没有隧道排除。
	moduleURL += "?v=" + po0FWScriptRev
	resp := map[string]any{
		"clash_rule":  "IP-CIDR,124.221.69.228/32,DIRECT,no-resolve",
		"openwrt_cmd": "curl -fsSL " + shellSingleQuote(openwrtURL) + " | sh",
	}
	if len(phone) > 0 {
		resp["module_url"] = moduleURL
		resp["shadowrocket_url"] = "shadowrocket://install?module=" + url.QueryEscape(moduleURL)
		names := make([]string, len(phone))
		for i, it := range phone {
			names[i] = it.Name
		}
		resp["phone_names"] = names
		if body.ClashCopy {
			resp["clash_tokens"] = strings.Join(po0FWTokenList(phone), "\n")
		}
		if body.V2rayNCopy {
			if cmd := buildPo0FWV2rayNCmd(po0FWTokenList(phone)); cmd != "" {
				resp["v2rayn_cmd"] = cmd
			}
		}
	}
	if len(pinned) > 0 {
		resp["router_cmd"] = "curl -fsSL " + shellSingleQuote(hostURL) + " | sh"
		names := make([]string, len(pinned))
		for i, it := range pinned {
			names[i] = it.Name
		}
		resp["router_names"] = names
	}
	action := "issued"
	if body.Rotate {
		action = "rotated"
	}
	db.WriteAudit(s.DB, u.ID, "settings.po0_fw_module", action, "")
	jsonOK(w, resp)
}
