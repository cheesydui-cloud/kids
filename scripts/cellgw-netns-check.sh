#!/usr/bin/env bash
# cellgw netns end-to-end drill — the S2 verification that a unit-test
# sandbox cannot do (audit v0.25.0, S2/M1). It builds three network
# namespaces and proves the REAL nftables path:
#
#   phone (10.203.0.2) ──veth── gw (10.203.0.1, cellgw + rules)
#                                  │veth
#                               web (203.0.113.99, TLS echo :443)
#
# Checks, all from the phone namespace:
#   1. DoT query for a foreign name → gateway IP answer, TTL 60
#      (proves 853 is NOT swallowed by the takeover REDIRECT — S2)
#   2. TLS to gatewayIP:443 with SNI example.test → bytes echo back
#      (proves REDIRECT + ct-mark accept in the input chain — S2;
#      also proves SO_ORIGINAL_DST port recovery: with the pre-v0.25.10
#      SOL_SOCKET bug this check can NEVER pass on a real kernel)
#   3. direct connection to the takeover port 15001 → refused/timeout
#      (proves unmarked external hits are dropped — with the shipped
#      0.0.0.0 takeover binding, the input chain is the only wall)
#   4. DoT from a non-whitelisted stranger namespace → no answer
#      (proves the whitelist drop)
#   5. TLS to gatewayIP:8443 with SNI → echo back (v0.25.10: proves
#      the recovered ORIGINAL port routes non-443 takeover too)
#   6. connect to gatewayIP:993 and say nothing → the server's
#      greeting still arrives (v0.25.10: server-speaks-first
#      protocols — IMAP/POP3/SMTP — are rescued by the association
#      cache after the sniff timeout; expect ~10s for this check)
#   7. connect to gatewayIP:22 (SSH) → refused immediately, NOT
#      taken over (v0.25.12: the REDIRECT used to swallow every
#      port but 853/15001, SSH included; sshd speaks first, the
#      proxy waits for a client byte, and the connection died
#      before the handshake — the operator was locked out of his
#      own node. 22 is in the protected set now: a SYN to it must
#      hit the gw namespace's own stack, where nothing listens, so
#      the only correct answer is an instant RST)
# Plus a host-side WARNING probe (not a check): other input-hook
# base chains with a drop policy on the machine running this drill
# (ufw/firewalld/docker) can still kill 853/15001 after cellgw's own
# chain accepts them — audit S5. The drill namespaces have none by
# construction, so this only inspects the real host ruleset.
#
# Requirements: root, ip, nft, go, openssl, dig, python3.
# NOTE (2026-12-25): this drill could NOT be executed in the Muse
# build sandbox — its seccomp profile blocks NETLINK_NETFILTER socket
# creation and setns(2), so nft cannot run there at all. Run it on the
# pilot node (or any root Linux box) before enabling the gateway for
# real. The rule semantics were additionally hand-traced rule by rule;
# see hidden_files/cellgw-fix-v0.25.1.md.
set -euo pipefail
cd "$(dirname "$0")/.."

if [ "$(id -u)" != "0" ]; then echo "must run as root" >&2; exit 1; fi
for b in ip nft go openssl dig python3; do command -v "$b" >/dev/null || { echo "missing: $b" >&2; exit 1; }; done
ip netns add cg-probe 2>/dev/null || { echo "cannot create netns (sandbox?); aborting" >&2; exit 1; }
ip netns del cg-probe

W="$(mktemp -d)"
NS_GW=cg-gw; NS_PH=cg-phone; NS_WEB=cg-web; NS_ST=cg-stranger
cleanup() {
	for ns in $NS_GW $NS_PH $NS_WEB $NS_ST; do ip netns del "$ns" 2>/dev/null || true; done
	kill $(cat "$W"/*.pid 2>/dev/null) 2>/dev/null || true
	rm -rf "$W" .netns-tmp
}
trap cleanup EXIT

echo "== build =="
go build -o "$W/nft-agent" ./cmd/nft-agent

echo "== certs (CA, gw.test leaf, example.test leaf) =="
openssl req -x509 -newkey rsa:2048 -keyout "$W/ca.key" -out "$W/ca.crt" -days 2 -nodes -subj "/CN=cellgw-netns-CA" 2>/dev/null
mkleaf() { # name
	openssl req -newkey rsa:2048 -keyout "$W/$1.key" -out "$W/$1.csr" -nodes -subj "/CN=$1" 2>/dev/null
	printf "subjectAltName=DNS:%s\n" "$1" >"$W/$1.ext"
	openssl x509 -req -in "$W/$1.csr" -CA "$W/ca.crt" -CAkey "$W/ca.key" -CAcreateserial -out "$W/$1.crt" -days 2 -extfile "$W/$1.ext" 2>/dev/null
}
mkleaf gw.test
mkleaf example.test

echo "== helpers (fake foreign DNS + TLS echo) =="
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
				A:   net.ParseIP("203.0.113.99"),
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
cat >"$W/echo.go" <<'EOF'
package main

import (
	"crypto/tls"
	"io"
	"net"
	"os"
)

func serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) { defer c.Close(); _, _ = io.Copy(c, c) }(c)
	}
}

func main() {
	cert, err := tls.LoadX509KeyPair(os.Args[1], os.Args[2])
	if err != nil {
		panic(err)
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	ln, err := tls.Listen("tcp", "203.0.113.99:443", cfg)
	if err != nil {
		panic(err)
	}
	ln2, err := tls.Listen("tcp", "203.0.113.99:8443", cfg)
	if err != nil {
		panic(err)
	}
	go serve(ln2)
	serve(ln)
}
EOF
go build -o "$W/echo" "$W/echo.go"
cat >"$W/greeting.go" <<'EOF'
package main

import (
	"io"
	"net"
)

// greeting is a server-speaks-first target (IMAP-style): it sends a
// banner before the client says anything, then echoes.
func main() {
	ln, err := net.Listen("tcp", "203.0.113.99:993")
	if err != nil {
		panic(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			_, _ = io.WriteString(c, "* OK ready\r\n")
			_, _ = io.Copy(c, c)
		}(c)
	}
}
EOF
go build -o "$W/greeting" "$W/greeting.go"

echo "== render rules via cellgw.RenderRules (in-tree helper) =="
mkdir -p .netns-tmp/render
cat >.netns-tmp/render/main.go <<'EOF'
package main

import (
	"fmt"
	"os"

	"nft/internal/cellgw"
)

func main() {
	cfg := cellgw.DefaultProfile()
	cfg.Enabled = true
	cfg.Domain = "gw.test"
	cfg.GatewayIP = "10.203.0.1"
	cfg.ClientCIDRs = []string{"10.203.0.0/24"}
	cfg.CertFile, cfg.KeyFile = "x", "y"
	script, err := cellgw.RenderRules(cfg)
	if err != nil {
		panic(err)
	}
	fmt.Print("add table inet cellgw\ndelete table inet cellgw\n")
	fmt.Print(script)
	os.Exit(0)
}
EOF
go run ./.netns-tmp/render >"$W/rules.nft"
grep -q "priority -110" "$W/rules.nft"
grep -q "dport != { 22, 853, 15001 }" "$W/rules.nft"
grep -q "ct mark 0xce110000" "$W/rules.nft"

echo "== namespaces =="
ip netns add $NS_GW; ip netns add $NS_PH; ip netns add $NS_WEB; ip netns add $NS_ST
ip link add veth-gw0 type veth peer name veth-ph0
ip link add veth-gw1 type veth peer name veth-web0
ip link add veth-gw2 type veth peer name veth-st0
ip link set veth-gw0 netns $NS_GW; ip link set veth-ph0 netns $NS_PH
ip link set veth-gw1 netns $NS_GW; ip link set veth-web0 netns $NS_WEB
ip link set veth-gw2 netns $NS_GW; ip link set veth-st0 netns $NS_ST
ip -n $NS_GW addr add 10.203.0.1/24 dev veth-gw0
ip -n $NS_GW addr add 203.0.113.1/24 dev veth-gw1
ip -n $NS_GW addr add 10.204.0.1/24 dev veth-gw2
ip -n $NS_PH addr add 10.203.0.2/24 dev veth-ph0
ip -n $NS_PH route add default via 10.203.0.1
ip -n $NS_WEB addr add 203.0.113.99/24 dev veth-web0
ip -n $NS_ST addr add 10.204.0.2/24 dev veth-st0
ip -n $NS_ST route add default via 10.204.0.1
for ns in $NS_GW $NS_PH $NS_WEB $NS_ST; do ip -n $ns link set lo up; done
ip -n $NS_GW link set veth-gw0 up; ip -n $NS_GW link set veth-gw1 up; ip -n $NS_GW link set veth-gw2 up
ip -n $NS_PH link set veth-ph0 up; ip -n $NS_WEB link set veth-web0 up; ip -n $NS_ST link set veth-st0 up

echo "== apply rules in gw namespace =="
ip netns exec $NS_GW nft -f "$W/rules.nft"
ip netns exec $NS_GW nft list table inet cellgw | head -30

echo "== start services =="
ip netns exec $NS_WEB "$W/echo" "$W/example.test.crt" "$W/example.test.key" &>"$W/echo.log" &
echo $! >"$W/echo.pid"
ip netns exec $NS_WEB "$W/greeting" &>"$W/greeting.log" &
echo $! >"$W/greeting.pid"
ip netns exec $NS_GW "$W/fakedns" &>"$W/fakedns.log" &
echo $! >"$W/fakedns.pid"
mkdir -p "$W/run"
cat >"$W/config.json" <<EOF
{"work_dir":"$W/run","profiles":[{"name":"default","enabled":true,
"domain":"gw.test","gateway_ip":"10.203.0.1","client_cidrs":["10.203.0.0/24"],
"cert_file":"$W/gw.test.crt","key_file":"$W/gw.test.key",
"dot_addr":":853","takeover_addr":"0.0.0.0:15001",
"foreign_upstream":"tcp://127.0.0.1:15353","ads_block":true,"exit_kind":"direct"}]}
EOF
ip netns exec $NS_GW "$W/nft-agent" cellgw --config "$W/config.json" &>"$W/cellgw.log" &
echo $! >"$W/cellgw.pid"
sleep 2
grep -q '"running":true' "$W/run/status.json" && echo "cellgw running in gw ns"

echo "== check 1: DoT from phone (853 must NOT be redirected) =="
OUT="$(ip netns exec $NS_PH env SSL_CERT_FILE="$W/ca.crt" dig @10.203.0.1 +tls +tls-hostname=gw.test +noall +answer +comments example.test A 2>&1)"
echo "$OUT" | grep -E "status:|example.test" || true
echo "$OUT" | grep -q "status: NOERROR"
echo "$OUT" | grep -qE "example.test\.\s+60\s+IN\s+A\s+10\.203\.0\.1"
echo "check 1 OK: DoT answered with gateway IP / TTL 60"

echo "== check 2: takeover end-to-end (443 -> REDIRECT -> echo) =="
OUT2="$(printf 'hello-netns' | ip netns exec $NS_PH openssl s_client -connect 10.203.0.1:443 -servername example.test -CAfile "$W/ca.crt" -quiet 2>/dev/null)"
echo "$OUT2" | grep -q "hello-netns"
echo "check 2 OK: taken-over TLS connection echoed back"

echo "== check 3: direct hit on takeover port must fail =="
if ip netns exec $NS_PH python3 -c "
import socket,sys
s=socket.socket(); s.settimeout(3)
try:
    s.connect(('10.203.0.1',15001)); print('CONNECTED'); sys.exit(0)
except Exception as e:
    print('refused:',e); sys.exit(1)
"; then
	echo "check 3 FAILED: takeover port reachable directly" >&2; exit 1
fi
echo "check 3 OK: takeover port not directly reachable"

echo "== check 4: DoT from non-whitelisted stranger must fail =="
if ip netns exec $NS_ST env SSL_CERT_FILE="$W/ca.crt" dig @10.203.0.1 +tls +tls-hostname=gw.test +time=3 +tries=1 +noall +answer example.test A 2>/dev/null | grep -q "10.203.0.1"; then
	echo "check 4 FAILED: stranger got a gateway answer" >&2; exit 1
fi
echo "check 4 OK: stranger source gets nothing"

echo "== check 5: takeover on a non-443 port (8443, original-port routing) =="
OUT5="$(printf 'hello-8443' | ip netns exec $NS_PH openssl s_client -connect 10.203.0.1:8443 -servername example.test -CAfile "$W/ca.crt" -quiet 2>/dev/null)"
echo "$OUT5" | grep -q "hello-8443"
echo "check 5 OK: non-443 takeover routed by the recovered original port"

echo "== check 6: server-speaks-first (993) rescued by the association cache (~10s) =="
# Refresh the association first (the phone "looked up" example.test),
# then connect and say NOTHING: only the assoc rescue can save this
# connection, after the sniff gives up waiting for a first byte.
ip netns exec $NS_PH env SSL_CERT_FILE="$W/ca.crt" dig @10.203.0.1 +tls +tls-hostname=gw.test +noall +answer example.test A >/dev/null 2>&1 || true
OUT6="$(ip netns exec $NS_PH python3 -c "
import socket
s=socket.create_connection(('10.203.0.1',993),timeout=20)
s.settimeout(20)
data=s.recv(64)
print(data.decode('utf-8','replace').strip())
")"
echo "$OUT6" | grep -q "OK ready"
echo "check 6 OK: greeting arrived without the client speaking first"

echo "== check 7: SSH port 22 must NOT be redirected into the takeover =="
# Nothing listens on 22 in the gw namespace. If 22 were still being
# REDIRECTed, the proxy would accept the connection and sit on it
# (waiting to sniff a first byte an SSH client never sends before
# the banner) — the connect would succeed or hang. Not redirected,
# the gw stack itself answers: instant RST = connection refused.
set +e
OUT7="$(ip netns exec $NS_PH python3 -c "
import socket,sys
s=socket.socket(); s.settimeout(3)
try:
    s.connect(('10.203.0.1',22)); print('connected'); sys.exit(0)
except ConnectionRefusedError:
    print('refused'); sys.exit(2)
except Exception as e:
    print('other:',e); sys.exit(1)
")"
RC7=$?
set -e
echo "port 22 probe: $OUT7 (rc=$RC7)"
if [ "$RC7" = "0" ]; then
	echo "check 7 FAILED: port 22 was accepted — it is still being redirected into the takeover" >&2; exit 1
fi
if [ "$RC7" != "2" ]; then
	echo "check 7 FAILED: port 22 was neither refused by the node stack nor accepted (rc=$RC7: $OUT7)" >&2; exit 1
fi
echo "check 7 OK: port 22 refused by the node's own stack, not taken over"

echo "== host probe (warning only): other input-hook drop chains on THIS machine =="
if nft list ruleset 2>/dev/null | grep -A3 "hook input" | grep -q "policy drop"; then
	echo "WARNING: this host has another input-hook base chain with policy drop."
	echo "         cellgw's accept is NOT final across base chains (audit S5):"
	echo "         verify 853/15001 stay reachable with the real firewall active,"
	echo "         or add explicit accepts for them in that firewall."
else
	echo "host probe: no competing input drop chain found"
fi

echo "NETNS CHECK OK"
