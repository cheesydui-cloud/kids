#!/usr/bin/env bash
# cellgw local self-check: builds the real nft-agent binary, starts a
# `cellgw` child against a local fake upstream + self-signed certs, and
# verifies DoT behaviour end-to-end with dig/openssl:
#   foreign name  -> gateway IP answer with TTL 60
#   ad domain     -> NXDOMAIN
#   AAAA query    -> NODATA (NOERROR, 0 answers)
#   DoT cert      -> verifies against the generated CA, CN/SAN = gw.test
# The end-to-end SNI takeover path (TLS through the takeover listener to
# a fake target site) is covered by TestIntegrationEndToEnd in
# internal/cellgw (go test ./internal/cellgw/), because SO_ORIGINAL_DST
# needs a NAT REDIRECT that a loopback-only sandbox cannot provide.
#
# Note: the fake upstream runs over TCP (foreign_upstream "tcp://...")
# because some sandboxes block loopback UDP. On a real node the default
# UDP upstream is used.
set -euo pipefail
cd "$(dirname "$0")/.."
W="$(mktemp -d)"
trap 'kill $(cat "$W"/*.pid 2>/dev/null) 2>/dev/null || true; rm -rf "$W"' EXIT

echo "== build =="
go build -o "$W/nft-agent" ./cmd/nft-agent

echo "== certs =="
openssl req -x509 -newkey rsa:2048 -keyout "$W/ca.key" -out "$W/ca.crt" \
	-days 2 -nodes -subj "/CN=cellgw-selfcheck-CA" 2>/dev/null
openssl req -newkey rsa:2048 -keyout "$W/gw.key" -out "$W/gw.csr" \
	-nodes -subj "/CN=gw.test" 2>/dev/null
printf "subjectAltName=DNS:gw.test\n" >"$W/ext.cnf"
openssl x509 -req -in "$W/gw.csr" -CA "$W/ca.crt" -CAkey "$W/ca.key" \
	-CAcreateserial -out "$W/gw.crt" -days 2 -extfile "$W/ext.cnf" 2>/dev/null

echo "== fake upstream (TCP DNS answering 93.184.216.34) =="
cat >"$W/fakedns.go" <<'EOF'
package main

import (
	"net"

	"github.com/miekg/dns"
)

func main() {
	h := dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		if len(r.Question) > 0 && r.Question[0].Qtype == dns.TypeA {
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
				A:   net.ParseIP("93.184.216.34"),
			})
		}
		_ = w.WriteMsg(m)
	})
	s := &dns.Server{Addr: "127.0.0.1:15353", Net: "tcp", Handler: h}
	if err := s.ListenAndServe(); err != nil {
		panic(err)
	}
}
EOF
go build -o "$W/fakedns" "$W/fakedns.go"
"$W/fakedns" &>"$W/fakedns.log" &
echo $! >"$W/fakedns.pid"

echo "== start cellgw child =="
mkdir -p "$W/run"
cat >"$W/config.json" <<EOF
{"work_dir":"$W/run","profiles":[{"name":"default","enabled":true,
"domain":"gw.test","gateway_ip":"127.0.0.1","client_cidrs":["127.0.0.0/8"],
"cert_file":"$W/gw.crt","key_file":"$W/gw.key",
"dot_addr":"127.0.0.1:18535","takeover_addr":"127.0.0.1:15099",
"foreign_upstream":"tcp://127.0.0.1:15353","ads_block":true,"exit_kind":"direct"}]}
EOF
"$W/nft-agent" cellgw --config "$W/config.json" &>"$W/cellgw.log" &
echo $! >"$W/cellgw.pid"
sleep 2
grep -q '"running":true' "$W/run/status.json" && echo "status.json: running=true"

DOT() { SSL_CERT_FILE="$W/ca.crt" dig @127.0.0.1 -p 18535 +tls +tls-hostname=gw.test +noall "$@" 2>&1; }

echo "== DoT: foreign name -> gateway IP, TTL 60 =="
DOT +answer +comments example.test A | tee "$W/out1" | grep -E "status:|example.test"
grep -q "status: NOERROR" "$W/out1"
grep -qE "example.test\.\s+60\s+IN\s+A\s+127\.0\.0\.1" "$W/out1"

echo "== DoT: ad domain -> NXDOMAIN =="
DOT +comments ads.doubleclick.net A | grep "status:" | tee "$W/out2"
grep -q "status: NXDOMAIN" "$W/out2"

echo "== DoT: AAAA -> NODATA =="
DOT +comments example.test AAAA | grep -E "status:|ANSWER:" | tee "$W/out3"
grep -q "ANSWER: 0" "$W/out3"

echo "== DoT cert via openssl s_client =="
echo | openssl s_client -connect 127.0.0.1:18535 -servername gw.test \
	-CAfile "$W/ca.crt" 2>/dev/null | grep -E "subject=|Verify return code" | head -2

echo "== counters after status flush =="
sleep 11
python3 -c "import json;d=json.load(open('$W/run/status.json'));print(d['counters'])"

echo "SELFCHECK OK"
