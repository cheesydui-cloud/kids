#!/usr/bin/env bash
# kids 节点 agent 安装脚本（由面板 /v1/install-agent 下发）
# 节点只连面板，不访问 GitHub。
# 用法（面板详情页已拼好）:
#   curl -fsSL http://面板:7788/v1/install-agent | bash -s -- --token <hex>
set -euo pipefail

INSTALL_DIR="/usr/local/sbin"
SYSTEMD_DIR="/etc/systemd/system"
ETC_DIR="/etc/nft"
# 面板生成脚本时会替换下一行；也可被 --panel-url / 环境变量覆盖。
KIDS_PANEL_URL_BAKED='__KIDS_PANEL_URL__'

die() { echo "错误: $*" >&2; exit 1; }
note() { printf '\033[36m%s\033[0m\n' "$*"; }
ok()   { printf '\033[32m%s\033[0m\n' "$*"; }
warn() { printf '\033[33m警告: %s\033[0m\n' "$*" >&2; }

require_val() {
  if [[ -z "${2:-}" || "${2:-}" == --* ]]; then
    die "$1 需要值（是否漏写了？）"
  fi
}

# proxy_port_banned is true for ports Po0 blocks in both directions.
proxy_port_banned() {
  case "$1" in
    80|443|8080|8443|8000|1080) return 0 ;;
    *) return 1 ;;
  esac
}

# proxy_listen_port prints the TCP port of a proxy URL.
proxy_listen_port() {
  local rest="${1#*://}"
  rest="${rest%%/*}"
  rest="${rest%%\?*}"
  rest="${rest##*@}"
  case "$rest" in
    *:*) ;;
    *) die "--proxy 缺少端口" ;;
  esac
  local port="${rest##*:}"
  case "$port" in
    ''|*[!0-9]*) die "--proxy 端口不合法" ;;
  esac
  printf '%s' "$port"
}

# proxy_unit_env prints systemd Environment lines for an http(s) proxy.
# Socks proxies are download-only; the long-running websocket cannot use them.
proxy_unit_env() {
  case "${INSTALL_PROXY:-}" in
    http://*|https://*)
      printf 'Environment=http_proxy=%s\n' "$INSTALL_PROXY"
      printf 'Environment=https_proxy=%s\n' "$INSTALL_PROXY"
      printf 'Environment=HTTP_PROXY=%s\n' "$INSTALL_PROXY"
      printf 'Environment=HTTPS_PROXY=%s\n' "$INSTALL_PROXY"
      printf 'Environment=no_proxy=localhost,127.0.0.1,::1\n'
      ;;
  esac
}

if [[ "${KIDS_INSTALL_LIB_ONLY:-}" == 1 ]]; then
  return 0 2>/dev/null || exit 0
fi

[[ ${EUID:-$(id -u)} -eq 0 ]] || die "请以 root 运行（精简系统往往没有 sudo）"

PANEL_URL="${KIDS_PANEL_URL:-}"
TOKEN="${AGENT_TOKEN:-}"
PORT_RANGE=""
RELAY_HOST=""
RELAY_HOST_V6=""
ALLOW_INSECURE="${NFTF_ALLOW_INSECURE:-}"
INSTALL_PROXY="${NFTF_CURL_PROXY:-}"
CURL_TLS=()
CURL_PROXY=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --panel-url) require_val --panel-url "${2:-}"; PANEL_URL="$2"; shift 2 ;;
    --panel-url=*) PANEL_URL="${1#*=}"; shift ;;
    --token) require_val --token "${2:-}"; TOKEN="$2"; shift 2 ;;
    --token=*) TOKEN="${1#*=}"; shift ;;
    --port-range) require_val --port-range "${2:-}"; PORT_RANGE="$2"; shift 2 ;;
    --port-range=*) PORT_RANGE="${1#*=}"; shift ;;
    --relay-host) require_val --relay-host "${2:-}"; RELAY_HOST="$2"; shift 2 ;;
    --relay-host=*) RELAY_HOST="${1#*=}"; shift ;;
    --relay-host-v6) require_val --relay-host-v6 "${2:-}"; RELAY_HOST_V6="$2"; shift 2 ;;
    --relay-host-v6=*) RELAY_HOST_V6="${1#*=}"; shift ;;
    --insecure) ALLOW_INSECURE=1; shift ;;
    --proxy) require_val --proxy "${2:-}"; INSTALL_PROXY="$2"; shift 2 ;;
    --proxy=*) INSTALL_PROXY="${1#*=}"; shift ;;
    -k|--insecure-tls) CURL_TLS=(-k); shift ;;
    -h|--help)
      cat <<'H'
kids 节点安装（只连面板）
  --panel-url URL   面板地址，缺省用脚本内置
  --token TOKEN     节点 token（必填）
  --port-range A-B  中继端口范围
  --relay-host H    数据面 IPv4/域名
  --relay-host-v6 H 数据面 IPv6
  --insecure        允许明文 http 控制信道
  --proxy URL       下载走代理。http(s) 代理会写入服务，供长期连接使用
  -k                curl 跳过 TLS 校验（自签证书）
H
      exit 0 ;;
    *) die "未知参数: $1" ;;
  esac
done

# The bake token must appear exactly once in this file (the assignment above).
# Never compare against that token here — ReplaceAll would turn
#   [[ $PANEL_URL != TOKEN ]]
# into "reject the real panel URL" and die with 「缺少面板地址」.
if [[ -z "$PANEL_URL" ]]; then
  PANEL_URL="${KIDS_PANEL_URL_BAKED:-}"
fi
if [[ -z "$PANEL_URL" && -r "$ETC_DIR/panel.url" ]]; then
  PANEL_URL="$(tr -d '[:space:]' <"$ETC_DIR/panel.url")"
fi
case "$PANEL_URL" in
  http://*|https://*|ws://*|wss://*) ;;
  *.*) PANEL_URL="http://$PANEL_URL" ;;
  *) die "缺少面板地址：加 --panel-url http://面板IP:7788（和 curl 同一个地址）" ;;
esac
[[ -n "$TOKEN" ]] || die "缺少 --token（在面板节点详情页复制）"

if [[ -n "$INSTALL_PROXY" ]]; then
  case "$INSTALL_PROXY" in
    *$'\n'*|*$'\r'*|*[[:space:]]*) die "--proxy 不能包含空白" ;;
  esac
  # Letters, digits, and URL punctuation only — keeps curl -x / nft-upgrade quoting simple.
  if ! printf '%s' "$INSTALL_PROXY" | grep -Eq '^[A-Za-z0-9._~:/?#[@!$&()*+,;=-]+$'; then
    die "--proxy 含有非法字符"
  fi
  case "$INSTALL_PROXY" in
    http://*|https://*|socks4://*|socks4a://*|socks5://*|socks5h://*) ;;
    *:[0-9]*) INSTALL_PROXY="http://$INSTALL_PROXY" ;;
    *) die "--proxy 只支持 http(s)://、socks5:// 或 host:port，例如 http://127.0.0.1:7890" ;;
  esac
  CURL_PROXY=(-x "$INSTALL_PROXY")
  proxy_port="$(proxy_listen_port "$INSTALL_PROXY")"
  if proxy_port_banned "$proxy_port"; then
    die "--proxy 端口 ${proxy_port} 已被封，请改用其它端口（例如 18443）"
  fi
  note "下载走代理: $INSTALL_PROXY"
  case "$INSTALL_PROXY" in
    http://*|https://*) ;;
    *) warn "socks 代理只用于本次下载。长期连接不会走这个代理。Po0 请改用 http://代理:端口" ;;
  esac
fi

case "$PANEL_URL" in
  https://*|http://*) ;;
  ws://*) PANEL_URL="http://${PANEL_URL#ws://}" ;;
  wss://*) PANEL_URL="https://${PANEL_URL#wss://}" ;;
  *) PANEL_URL="http://$PANEL_URL" ;;
esac
PANEL_URL="${PANEL_URL%/}"

m="$(uname -m)"
case "$m" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die "不支持的架构: $m（需要 linux/amd64 或 linux/arm64）" ;;
esac

need=()
command -v curl >/dev/null 2>&1 || need+=(curl)
command -v nft >/dev/null 2>&1 || need+=(nftables)
command -v tc >/dev/null 2>&1 || need+=(iproute2)
command -v systemctl >/dev/null 2>&1 || die "需要 systemd（未找到 systemctl）"
if [[ ${#need[@]} -gt 0 ]]; then
  command -v apt-get >/dev/null 2>&1 || die "缺少依赖: ${need[*]}，请先安装"
  note "安装缺失依赖: ${need[*]}"
  DEBIAN_FRONTEND=noninteractive apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${need[@]}" \
    || die "自动安装依赖失败: ${need[*]}"
fi

tmp="$(mktemp -d)"
cleanup_tmp() {
  if [[ -n "${tmp:-}" && -d "$tmp" ]]; then
    rm -rf "$tmp"
    note "已清除临时目录: $tmp"
  fi
  # Leftover atomic-replace files from a previous failed upgrade.
  shopt -s nullglob
  local leftovers=(/usr/local/sbin/.nft-upgrade-* /tmp/nft-agent* /tmp/install-agent.sh)
  shopt -u nullglob
  if [[ ${#leftovers[@]} -gt 0 ]]; then
    rm -f -- "${leftovers[@]}" 2>/dev/null || true
    note "已清除残留文件: ${leftovers[*]}"
  fi
}
trap 'cleanup_tmp' EXIT
hdr="$tmp/hdr"
bin="$tmp/nft-agent"
url="$PANEL_URL/v1/binary?arch=$ARCH"

# Resumable download: dl_resume <url> <dest> [extra curl args...]
# Domestic links to the overseas panel reset mid-transfer (observed:
# HTTP/2 stream cut at 15.4%, then the old one-shot curl died and the
# install never finished). --http1.1 avoids the HTTP/2 stream-reset
# failure mode; -C - resumes from the bytes already on disk. The retry
# loop lives HERE, not in curl: curl's own --retry restarts every attempt
# at byte 0 even with -C - (verified against a mock server that cuts the
# first transfer — all internal retries sent no Range header), while a
# FRESH curl invocation stats the existing file and sends Range. Up to
# 10 fresh invocations, 3s apart, any error retried. Resume is only safe
# because the result is SHA256-verified below against the panel's
# X-SHA256 header; a failed check deletes the file and re-downloads from
# scratch once — a spliced file is never installed.
dl_resume() {
  local url="$1" dest="$2"
  shift 2
  local attempt
  for attempt in 1 2 3 4 5 6 7 8 9 10; do
    if curl -fL --http1.1 -C - --connect-timeout 20 --progress-bar \
        "${CURL_TLS[@]}" "${CURL_PROXY[@]}" "$@" "$url" -o "$dest"; then
      return 0
    fi
    if [[ "$attempt" -lt 10 ]]; then
      note "下载中断（第 ${attempt} 次尝试），3 秒后断点续传…"
      sleep 3
    fi
  done
  return 1
}

note "[1/4] 从面板下载 nft-agent ($ARCH) ..."
note "      $url"
for try in 1 2; do
  if [[ "$try" -eq 2 ]]; then
    note "校验未过，删除后全量重下一次"
    rm -f "$bin"
  fi
  dl_resume "$url" "$bin" -D "$hdr" \
    || die "从面板下载失败。请确认本机能访问 $PANEL_URL（或代理可达），且面板已升级到含节点安装接口的版本"

  size="$(wc -c < "$bin" | tr -d ' ')"
  if [[ -z "$size" || "$size" -lt 1048576 ]]; then
    head -c 200 "$bin" >&2 || true
    die "下载内容不是二进制（${size:-0} bytes）。面板可能还没准备好 agent，请先升级面板"
  fi

  want="$(awk 'BEGIN{IGNORECASE=1} /^X-SHA256:/{print $2}' "$hdr" | tr -d '\r' | tail -1)"
  got="$(sha256sum "$bin" | awk '{print $1}')"
  if [[ -z "$want" || "$got" == "$want" ]]; then
    break
  fi
  if [[ "$try" -eq 2 ]]; then
    die "sha256 校验失败（期望 ${want:0:12}…，实际 ${got:0:12}…）"
  fi
  note "sha256 校验失败（期望 ${want:0:12}…，实际 ${got:0:12}…）"
done
ver="$(awk 'BEGIN{IGNORECASE=1} /^X-Agent-Version:/{print $2}' "$hdr" | tr -d '\r' | tail -1)"
ver="${ver:-panel}"

note "[2/4] 安装到 $INSTALL_DIR ..."
mkdir -p "$INSTALL_DIR" "$ETC_DIR"
install -m 0755 "$bin" "$INSTALL_DIR/nft-agent"
printf '%s' "$ver" >"$ETC_DIR/agent.version"
printf '%s' "$got" >"$ETC_DIR/agent.sha"
umask 077
printf '%s' "$TOKEN" >"$ETC_DIR/panel.token"
chmod 600 "$ETC_DIR/panel.token"
printf '%s' "$PANEL_URL" >"$ETC_DIR/panel.url"

ws="$PANEL_URL"
case "$ws" in
  https://*) ws="wss://${ws#https://}" ;;
  http://*)  ws="ws://${ws#http://}" ;;
esac
case "$ws" in
  *"/v1/agents"|*"/v1/agents/") ;;
  */) ws="${ws}v1/agents" ;;
  *)  ws="${ws}/v1/agents" ;;
esac

insecure_arg=""
case "$ws" in
  ws://*)
    if [[ -n "$ALLOW_INSECURE" ]]; then
      warn "使用明文控制信道 $ws（仅限内网/测试）"
      insecure_arg=" --insecure-connect"
    else
      die "面板是 http://，控制信道为明文。确认后请加 --insecure"
    fi
    ;;
esac

extra=" --connect $ws --panel-token-file $ETC_DIR/panel.token"
[[ -n "$PORT_RANGE" ]] && extra+=" --port-range $PORT_RANGE"
[[ -n "$RELAY_HOST" ]] && extra+=" --relay-host $RELAY_HOST"
[[ -n "$RELAY_HOST_V6" ]] && extra+=" --relay-host-v6 $RELAY_HOST_V6"
extra+="$insecure_arg"

cat >"$SYSTEMD_DIR/nft-daemon.service" <<EOF
[Unit]
Description=nft host daemon (nftables controller)
After=network-online.target nftables.service
Wants=network-online.target
# 0 disables the burst cap. The default cap stops Restart=always after a
# few failures and the node stays offline until reset-failed.
StartLimitIntervalSec=0

[Service]
Type=simple
$(proxy_unit_env)
ExecStart=$INSTALL_DIR/nft-agent daemon$extra
Restart=always
RestartSec=3
WatchdogSec=60
NotifyAccess=main
LimitNOFILE=1048576
RuntimeDirectory=nft
RuntimeDirectoryMode=0750
StateDirectory=nft
StateDirectoryMode=0750

[Install]
WantedBy=multi-user.target
EOF

proxy_flag=""
curl_proxy_flag=""
if [[ -n "$INSTALL_PROXY" ]]; then
  proxy_flag=" --proxy $(printf '%q' "$INSTALL_PROXY")"
  curl_proxy_flag="-x $(printf '%q' "$INSTALL_PROXY") "
fi
cat >"$INSTALL_DIR/nft-upgrade" <<UP
#!/usr/bin/env bash
set -euo pipefail
curl -fsSL ${CURL_TLS[*]+"${CURL_TLS[*]} "}${curl_proxy_flag:-}$PANEL_URL/v1/install-agent | bash -s -- --token "\$(cat $ETC_DIR/panel.token)" ${PORT_RANGE:+--port-range $PORT_RANGE} ${RELAY_HOST:+--relay-host $RELAY_HOST} ${RELAY_HOST_V6:+--relay-host-v6 $RELAY_HOST_V6} ${ALLOW_INSECURE:+--insecure}${proxy_flag}
UP
chmod 0755 "$INSTALL_DIR/nft-upgrade"

note "[3/4] 启动 nft-daemon ..."
systemctl daemon-reload
systemctl enable nft-daemon.service
# 启动次数超限后 unit 停在 failed。不清理的话，这次升级替换了二进制也不会起来。
systemctl reset-failed nft-daemon.service || true
systemctl restart nft-daemon.service
sleep 1
if systemctl is-active --quiet nft-daemon.service; then
  ok "===== Agent 已安装并启动 ====="
else
  warn "服务未处于 active，请看日志: journalctl -u nft-daemon.service -n 80 --no-pager"
fi

note "[4/4] 清除临时脚本和下载缓存 ..."
cleanup_tmp
trap - EXIT
echo "面板:     $PANEL_URL"
echo "控制信道: $ws"
echo "架构:     linux-$ARCH"
echo "版本:     $ver"
echo "sha256:   $got"
echo "日志:     journalctl -u nft-daemon.service -f"
case "${INSTALL_PROXY:-}" in
  http://*|https://*)
    echo "出口代理只用于连接面板，不是这台机器的对外地址。"
    guess="$(ip -4 -o addr show scope global 2>/dev/null | awk '
      $2 == "lo" || $2 ~ /^(docker|br-|veth|cni|flannel|kube|virbr|tun|tap)/ { next }
      {
        split($4, a, "/")
        ip = a[1]
        if (ip ~ /^(10\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[01])\.|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.|169\.254\.|127\.)/) next
        print ip
        exit
      }
    ' || true)"
    if [[ -z "$guess" ]]; then
      for meta in \
        http://metadata.tencentyun.com/latest/meta-data/public-ipv4 \
        http://100.100.100.200/latest/meta-data/eipv4 \
        http://169.254.169.254/latest/meta-data/public-ipv4
      do
        guess="$(curl -fsS --noproxy '*' --max-time 2 "$meta" 2>/dev/null | tr -d '[:space:]' || true)"
        case "$guess" in
          [0-9]*.[0-9]*.[0-9]*.[0-9]*) break ;;
          *) guess="" ;;
        esac
      done
    fi
    if [[ -n "$guess" ]]; then
      echo "对外地址请填: $guess"
      echo "不要填代理地址。到面板保存后，这个字段不会再被代理地址覆盖。"
    else
      echo "没有自动识别到公网地址。请到云控制台查看这台机器的公网 IP，填到面板的对外地址。不要填代理地址。"
    fi
    ;;
esac
