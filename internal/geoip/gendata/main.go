// Command gendata compiles a DB-IP free country-lite CSV into the compact
// breakpoint binary the panel embeds (see internal/geoip).
//
// Usage: go run ./internal/geoip/gendata dbip-country-lite-YYYY-MM.csv[.gz] internal/geoip/country.bin
//
// Data source: https://download.db-ip.com/free/dbip-country-lite-YYYY-MM.csv.gz
// (free edition, "IP Geolocation by DB-IP", https://db-ip.com). Re-run with a
// fresh monthly file to refresh the embedded data, then rebuild the panel.
package main

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strings"
)

// event is a sweep-line point: at ip, the country becomes cc ("" = none).
type event struct {
	ip netip.Addr
	cc string
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: gendata <dbip-country-lite.csv[.gz]> <out.bin>")
		os.Exit(2)
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		fatal(err)
	}
	defer f.Close()
	var rd io.Reader = f
	if strings.HasSuffix(os.Args[1], ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			fatal(err)
		}
		defer gz.Close()
		rd = gz
	}

	var events []event
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	rows := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 3 {
			continue
		}
		start, err1 := netip.ParseAddr(strings.Trim(parts[0], `"`))
		end, err2 := netip.ParseAddr(strings.Trim(parts[1], `"`))
		cc := strings.ToUpper(strings.Trim(parts[2], `"`))
		if err1 != nil || err2 != nil || start.Is4() != end.Is4() {
			continue
		}
		if len(cc) != 2 || cc == "ZZ" {
			cc = "" // reserved/unknown: a gap, not a country
		}
		rows++
		events = append(events, event{start, cc})
		if next := end.Next(); next.IsValid() {
			events = append(events, event{next, ""})
		}
	}
	if err := sc.Err(); err != nil {
		fatal(err)
	}

	// Sweep: at equal ips the LAST event in file order wins (stable sort
	// keeps file order within one ip), so drop all but the last of each
	// ip group, then walk each family with its own running country and
	// emit a breakpoint only where the country actually changes.
	sort.SliceStable(events, func(i, j int) bool { return events[i].ip.Compare(events[j].ip) < 0 })
	dedup := events[:0]
	for i, ev := range events {
		if i+1 < len(events) && events[i+1].ip == ev.ip {
			continue
		}
		dedup = append(dedup, ev)
	}

	countries := map[string]uint16{"": 0}
	ccList := []string{""}
	ccIdx := func(cc string) uint16 {
		if idx, ok := countries[cc]; ok {
			return idx
		}
		idx := uint16(len(ccList))
		countries[cc] = idx
		ccList = append(ccList, cc)
		return idx
	}

	type bp struct {
		ip netip.Addr
		cc uint16
	}
	var v4, v6 []bp
	cur4, cur6 := "", ""
	for _, ev := range dedup {
		if ev.ip.Is4() {
			if ev.cc == cur4 && len(v4) > 0 {
				continue
			}
			cur4 = ev.cc
			v4 = append(v4, bp{ev.ip, ccIdx(cur4)})
		} else {
			if ev.cc == cur6 && len(v6) > 0 {
				continue
			}
			cur6 = ev.cc
			v6 = append(v6, bp{ev.ip, ccIdx(cur6)})
		}
	}

	out, err := os.Create(os.Args[2])
	if err != nil {
		fatal(err)
	}
	defer out.Close()
	w := bufio.NewWriter(out)
	w.WriteString("KGC1")
	binary.Write(w, binary.BigEndian, uint16(len(ccList)))
	for _, cc := range ccList {
		var b [2]byte
		copy(b[:], cc)
		w.Write(b[:])
	}
	binary.Write(w, binary.BigEndian, uint32(len(v4)))
	var tmp [4]byte
	for _, p := range v4 {
		a := p.ip.As4()
		copy(tmp[:], a[:])
		w.Write(tmp[:])
		binary.Write(w, binary.BigEndian, p.cc)
	}
	binary.Write(w, binary.BigEndian, uint32(len(v6)))
	for _, p := range v6 {
		a := p.ip.As16()
		w.Write(a[:])
		binary.Write(w, binary.BigEndian, p.cc)
	}
	if err := w.Flush(); err != nil {
		fatal(err)
	}
	fmt.Printf("rows=%d countries=%d v4bp=%d v6bp=%d\n", rows, len(ccList)-1, len(v4), len(v6))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "gendata:", err)
	os.Exit(1)
}
