// Package geoip maps IP addresses to ISO 3166-1 alpha-2 country codes using
// an embedded, offline country-range table. No network access is involved in
// a lookup; unknown or private addresses return "".
//
// Data: DB-IP free country lite (https://db-ip.com), "IP Geolocation by
// DB-IP". The table ships as country.bin.gz, generated from the monthly
// dbip-country-lite CSV by internal/geoip/gendata; rebuild that file with a
// fresh CSV to refresh the data (see gendata's usage comment).
package geoip

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/binary"
	"fmt"
	"io"
	"net/netip"
	"sort"
	"sync"
)

//go:embed country.bin.gz
var compressed []byte

var (
	loadOnce sync.Once
	loadErr  error
	v4Start  []uint32
	v4CC     []uint16
	v6Start  []netip.Addr
	v6CC     []uint16
	ccTable  []string
)

func load() {
	raw, err := decompress()
	if err != nil {
		loadErr = err
		return
	}
	r := bytes.NewReader(raw)
	magic := make([]byte, 4)
	if _, err := io.ReadFull(r, magic); err != nil || string(magic) != "KGC1" {
		loadErr = fmt.Errorf("geoip: bad data magic")
		return
	}
	var ncc uint16
	if err := binary.Read(r, binary.BigEndian, &ncc); err != nil {
		loadErr = err
		return
	}
	ccTable = make([]string, ncc)
	for i := range ccTable {
		var b [2]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			loadErr = err
			return
		}
		ccTable[i] = string(bytes.TrimRight(b[:], "\x00"))
	}
	var n4 uint32
	if err := binary.Read(r, binary.BigEndian, &n4); err != nil {
		loadErr = err
		return
	}
	v4Start = make([]uint32, n4)
	v4CC = make([]uint16, n4)
	var tmp [4]byte
	for i := range v4Start {
		if _, err := io.ReadFull(r, tmp[:]); err != nil {
			loadErr = err
			return
		}
		v4Start[i] = binary.BigEndian.Uint32(tmp[:])
		if err := binary.Read(r, binary.BigEndian, &v4CC[i]); err != nil {
			loadErr = err
			return
		}
	}
	var n6 uint32
	if err := binary.Read(r, binary.BigEndian, &n6); err != nil {
		loadErr = err
		return
	}
	v6Start = make([]netip.Addr, n6)
	v6CC = make([]uint16, n6)
	var b16 [16]byte
	for i := range v6Start {
		if _, err := io.ReadFull(r, b16[:]); err != nil {
			loadErr = err
			return
		}
		v6Start[i] = netip.AddrFrom16(b16)
		if err := binary.Read(r, binary.BigEndian, &v6CC[i]); err != nil {
			loadErr = err
			return
		}
	}
}

func decompress() ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	return io.ReadAll(gz)
}

// Country returns the ISO alpha-2 country code for ip, or "" when the
// address is private, reserved, or not covered by the table. It never
// guesses: no coverage means no country.
func Country(ip netip.Addr) string {
	if !ip.IsValid() {
		return ""
	}
	loadOnce.Do(load)
	if loadErr != nil {
		return ""
	}
	if ip.Is4In6() {
		ip = ip.Unmap()
	}
	if ip.Is4() {
		a := ip.As4()
		v := binary.BigEndian.Uint32(a[:])
		i := sort.Search(len(v4Start), func(i int) bool { return v4Start[i] > v }) - 1
		if i < 0 {
			return ""
		}
		return ccTable[v4CC[i]]
	}
	i := sort.Search(len(v6Start), func(i int) bool { return v6Start[i].Compare(ip) > 0 }) - 1
	if i < 0 {
		return ""
	}
	return ccTable[v6CC[i]]
}

// CountryOf parses a textual IP (or returns "" for hostnames and junk).
func CountryOf(ipStr string) string {
	ip, err := netip.ParseAddr(ipStr)
	if err != nil {
		return ""
	}
	return Country(ip)
}
