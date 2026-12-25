package cellgw

import (
	"bufio"
	"io"
	"sort"
	"strings"
)

// DomainSet is a suffix-matching set of domain names: an entry
// "example.com" matches "example.com" and every subdomain of it. It backs
// the custom direct/proxy lists, the ads list, and the geosite-CN list.
//
// The set is populated from plain-text lists (one domain per line, '#'
// comments). Loading a compiled v2ray geosite .dat is deliberately not
// done here: the agent's ruleset pipeline ships the CN/ads snapshots as
// text (see ruleset.go), keeping this package free of protobuf plumbing.
type DomainSet struct {
	exact    map[string]struct{}
	suffixes []string // sorted, for binary search over reversed labels
	rev      map[string]struct{}
}

// NewDomainSet builds a set from domain strings (any case, optional
// leading dot, optional trailing dot).
func NewDomainSet(domains ...string) *DomainSet {
	s := &DomainSet{exact: map[string]struct{}{}, rev: map[string]struct{}{}}
	for _, d := range domains {
		s.add(d)
	}
	s.finish()
	return s
}

// LoadDomainSet reads one-domain-per-line text.
func LoadDomainSet(r io.Reader) (*DomainSet, error) {
	s := &DomainSet{exact: map[string]struct{}{}, rev: map[string]struct{}{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		// Tolerate hosts-file style "0.0.0.0 domain" lines (ads lists).
		if f := strings.Fields(line); len(f) == 2 && (f[0] == "0.0.0.0" || f[0] == "127.0.0.1") {
			line = f[1]
		}
		s.add(line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	s.finish()
	return s, nil
}

func normalizeDomain(d string) string {
	d = strings.ToLower(strings.TrimSpace(d))
	d = strings.TrimPrefix(d, ".")
	d = strings.TrimSuffix(d, ".")
	return d
}

func (s *DomainSet) add(d string) {
	d = normalizeDomain(d)
	if d == "" || strings.ContainsAny(d, " \t/") {
		return
	}
	s.exact[d] = struct{}{}
	s.rev[reverseLabels(d)] = struct{}{}
}

func (s *DomainSet) finish() {
	s.suffixes = s.suffixes[:0]
	for r := range s.rev {
		s.suffixes = append(s.suffixes, r)
	}
	sort.Strings(s.suffixes)
}

func reverseLabels(d string) string {
	parts := strings.Split(d, ".")
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, ".")
}

// Contains reports whether name or any parent domain of it is in the set.
func (s *DomainSet) Contains(name string) bool {
	if s == nil {
		return false
	}
	name = normalizeDomain(name)
	if name == "" {
		return false
	}
	if _, ok := s.exact[name]; ok {
		return true
	}
	// Walk parent domains via the reversed-label sorted slice: any entry
	// that is a label-prefix of the reversed query is a suffix match.
	rev := reverseLabels(name)
	i := sort.SearchStrings(s.suffixes, rev)
	// Entries equal to rev or starting with rev+"." — check the candidate
	// at i and, because sort order groups them, the one just before too
	// (an exact parent sorts before the child).
	for _, idx := range []int{i - 1, i} {
		if idx < 0 || idx >= len(s.suffixes) {
			continue
		}
		e := s.suffixes[idx]
		if e == rev || strings.HasPrefix(rev, e+".") {
			return true
		}
	}
	return false
}

// Len returns the number of entries.
func (s *DomainSet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.exact)
}
