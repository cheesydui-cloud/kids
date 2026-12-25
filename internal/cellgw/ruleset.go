package cellgw

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// Ruleset snapshot filenames inside the work dir. The agent's ruleset
// pipeline (or the operator, in phase 1) drops refreshed snapshots
// here; the child picks them up at start.
const (
	rulesetGeositeFile = "geosite_cn.txt"
	rulesetAdsFile     = "ads.txt"
	rulesetGeoIPFile   = "geoip_cn.txt"
)

// Built-in fallbacks keep the gateway functional (if conservative) when
// no snapshot has been delivered yet: a small set of unmistakably
// domestic domains and the APNIC CN allocations' best-known blocks.
// They are a floor, not a substitute for real snapshots — the status
// reports version "builtin-fallback" so the panel can show it.
var builtinGeositeCN = []string{
	"cn", "baidu.com", "qq.com", "taobao.com", "tmall.com", "jd.com",
	"alipay.com", "weixin.qq.com", "163.com", "126.com", "sina.com.cn",
	"weibo.com", "bilibili.com", "zhihu.com", "douyin.com", "meituan.com",
	"ctrip.com", "12306.cn", "gov.cn", "edu.cn", "mi.com", "huawei.com",
	"netease.com", "sohu.com", "ifeng.com", "youku.com", "iqiyi.com",
}

var builtinAds = []string{
	"doubleclick.net", "googlesyndication.com", "googleadservices.com",
	"ads.yahoo.com", "adservice.google.com", "pagead2.googlesyndication.com",
	"tanx.com", "alimama.com", "umeng.com", "cnzz.com",
}

var builtinGeoIPCN = []string{
	"1.0.1.0/24", "1.0.8.0/21", "1.24.0.0/13", "14.0.0.0/8",
	"27.0.0.0/8", "36.0.0.0/8", "39.0.0.0/8", "42.0.0.0/8",
	"49.0.0.0/8", "58.0.0.0/8", "59.0.0.0/8", "60.0.0.0/8",
	"61.0.0.0/8", "101.0.0.0/8", "106.0.0.0/8", "110.0.0.0/8",
	"111.0.0.0/8", "112.0.0.0/8", "113.0.0.0/8", "114.0.0.0/8",
	"115.0.0.0/8", "116.0.0.0/8", "117.0.0.0/8", "118.0.0.0/8",
	"119.0.0.0/8", "120.0.0.0/8", "121.0.0.0/8", "122.0.0.0/8",
	"123.0.0.0/8", "124.0.0.0/8", "125.0.0.0/8", "175.0.0.0/8",
	"180.0.0.0/8", "182.0.0.0/8", "183.0.0.0/8", "202.0.0.0/8",
	"210.0.0.0/8", "211.0.0.0/8", "218.0.0.0/8", "219.0.0.0/8",
	"220.0.0.0/8", "221.0.0.0/8", "222.0.0.0/8", "223.0.0.0/8",
}

// LoadRuleSets reads snapshots from dir, falling back per-file to the
// built-in sets. The returned Version is a content hash when all three
// snapshots came from disk, else "builtin-fallback".
func LoadRuleSets(dir string) RuleSets {
	sets := RuleSets{Version: "builtin-fallback"}
	allDisk := true
	hash := sha256.New()

	loadDomains := func(name string, fallback []string) *DomainSet {
		if dir != "" {
			if f, err := os.Open(filepath.Join(dir, name)); err == nil {
				defer f.Close()
				if s, err := LoadDomainSet(f); err == nil && s.Len() > 0 {
					if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
						hash.Write(b)
					}
					return s
				}
			}
		}
		allDisk = false
		return NewDomainSet(fallback...)
	}
	loadCIDRs := func(name string, fallback []string) *CIDRSet {
		if dir != "" {
			if f, err := os.Open(filepath.Join(dir, name)); err == nil {
				defer f.Close()
				if s, err := LoadCIDRSet(f); err == nil && s.Len() > 0 {
					if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
						hash.Write(b)
					}
					return s
				}
			}
		}
		allDisk = false
		return NewCIDRSet(fallback...)
	}

	sets.GeositeCN = loadDomains(rulesetGeositeFile, builtinGeositeCN)
	sets.Ads = loadDomains(rulesetAdsFile, builtinAds)
	sets.GeoIPCN = loadCIDRs(rulesetGeoIPFile, builtinGeoIPCN)
	if allDisk {
		sets.Version = "sha256:" + hex.EncodeToString(hash.Sum(nil))[:16]
	}
	return sets
}

// WriteRuleSetSnapshot writes one snapshot file (used by tests and by
// the agent when the panel pushes refreshed lists).
func WriteRuleSetSnapshot(dir, name string, lines []string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}
