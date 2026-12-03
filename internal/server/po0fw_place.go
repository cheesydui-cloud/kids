package server

import (
	_ "embed"
	"log"
	"net"
	"strings"
	"sync"

	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
)

// Place names come from the embedded ip2region IPv4 database.
// https://github.com/lionsoul2014/ip2region
//
//go:embed ip2region_v4.xdb
var po0FWPlaceDB []byte

var po0FWPlaceLookup = lookupPo0FWPlace

var (
	po0FWPlaceOnce     sync.Once
	po0FWPlaceMu       sync.Mutex
	po0FWPlaceSearcher *xdb.Searcher
)

func lookupPo0FWPlace(entry string) string {
	query := po0FWPlaceQueryIP(entry)
	if query == "" {
		return ""
	}
	searcher := po0FWPlaceSearcherOnce()
	if searcher == nil {
		return ""
	}
	po0FWPlaceMu.Lock()
	region, err := searcher.Search(query)
	po0FWPlaceMu.Unlock()
	if err != nil || region == "" {
		return ""
	}
	return po0FWPlaceLabel(region)
}

func po0FWPlaceSearcherOnce() *xdb.Searcher {
	po0FWPlaceOnce.Do(func() {
		searcher, err := xdb.NewWithBuffer(xdb.IPv4, po0FWPlaceDB)
		if err != nil {
			log.Printf("po0 place: database unavailable")
			return
		}
		po0FWPlaceSearcher = searcher
	})
	return po0FWPlaceSearcher
}

func po0FWPlaceQueryIP(entry string) string {
	host := strings.TrimSpace(entry)
	if i := strings.Index(host, "/"); i >= 0 {
		host = strings.TrimSpace(host[:i])
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return ""
	}
	v4 := ip.To4()
	if v4 == nil {
		return ""
	}
	if v4[3] == 0 {
		v4[3] = 1
	}
	return v4.String()
}

func po0FWPlaceLabel(region string) string {
	parts := strings.Split(region, "|")
	field := func(i int) string {
		if i >= len(parts) {
			return ""
		}
		s := strings.TrimSpace(parts[i])
		if s == "" || s == "0" {
			return ""
		}
		return s
	}
	country, province, city := field(0), field(1), field(2)
	if country == "Reserved" || province == "Reserved" {
		return ""
	}
	if country == "中国" || country == "" {
		return po0FWChinaPlace(province, city)
	}
	loc := city
	if loc == "" {
		loc = province
	}
	if loc == "" || strings.EqualFold(loc, country) {
		return country
	}
	return country + " " + loc
}

func po0FWChinaPlace(province, city string) string {
	p, c := shortChinaPlace(province), shortChinaPlace(city)
	if p == "" {
		return c
	}
	if c == "" || c == p || strings.HasPrefix(c, p) || strings.HasPrefix(p, c) {
		if c != "" {
			return c
		}
		return p
	}
	return p + " " + c
}

func shortChinaPlace(s string) string {
	for _, suf := range []string{"维吾尔自治区", "回族自治区", "壮族自治区", "特别行政区", "自治区", "省", "市"} {
		if strings.HasSuffix(s, suf) && len([]rune(s)) > len([]rune(suf)) {
			return strings.TrimSuffix(s, suf)
		}
	}
	return s
}
