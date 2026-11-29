#!/usr/bin/env bash
# kids Po0 出口机代理。由面板 /v1/po0-exit 下发。
# 面板给出口机的命令是：
#   curl -fsSL -o /tmp/kids-po0-exit.sh 面板/v1/po0-exit && bash /tmp/kids-po0-exit.sh
# 必须用 bash 执行这个文件。不要 source，也不要把它贴进登录 shell。
set -u

if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
  echo "请用 bash /tmp/kids-po0-exit.sh 执行，不要 source。"
  return 1 2>/dev/null || exit 1
fi

listen_ip=""
listen_port="18443"
panel_url=""

die() {
  echo "错误: $*"
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --listen)
      [[ -n "${2:-}" && "${2:-}" != --* ]] || die "--listen 需要地址"
      listen_ip="$2"
      shift 2
      ;;
    --port)
      [[ -n "${2:-}" && "${2:-}" != --* ]] || die "--port 需要端口"
      listen_port="$2"
      shift 2
      ;;
    --panel-url)
      [[ -n "${2:-}" && "${2:-}" != --* ]] || die "--panel-url 需要面板地址"
      panel_url="${2%/}"
      shift 2
      ;;
    *)
      die "未知参数: $1"
      ;;
  esac
done

case "$listen_port" in
  ''|*[!0-9]*) die "端口不正确: $listen_port" ;;
esac
if [[ "$listen_port" -lt 1 || "$listen_port" -gt 65535 ]]; then
  die "端口不正确: $listen_port"
fi
case "$listen_port" in
  80|443|8080|8443|8000|1080)
    die "端口 $listen_port 在 Po0 上被封，请改用其它端口，例如 18443"
    ;;
esac

is_private_ip() {
  [[ "$1" =~ ^10\.([0-9]{1,3}\.){2}[0-9]{1,3}$ ]] && return 0
  [[ "$1" =~ ^192\.168\.[0-9]{1,3}\.[0-9]{1,3}$ ]] && return 0
  [[ "$1" =~ ^172\.(1[6-9]|2[0-9]|3[0-1])\.[0-9]{1,3}\.[0-9]{1,3}$ ]] && return 0
  [[ "$1" =~ ^100\.(6[4-9]|[7-9][0-9]|1[0-1][0-9]|12[0-7])\.[0-9]{1,3}\.[0-9]{1,3}$ ]] && return 0
  return 1
}

if [[ -z "$listen_ip" ]]; then
  # Prefer a private address. A machine with only a public address still works:
  # Po0 connects to that public IP on the proxy port.
  listen_ip="$(ip -4 -o addr show scope global | awk '
    $2 == "lo" || $2 ~ /^(docker|br-|veth|cni|flannel|kube)/ { next }
    {
      split($4, a, "/")
      ip = a[1]
      if (ip ~ /^169\.254\./) next
      priv = (ip ~ /^10\./ || ip ~ /^192\.168\./ || ip ~ /^172\.(1[6-9]|2[0-9]|3[01])\./ || ip ~ /^100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\./)
      if (priv) {
        if (!private_ip) private_ip = ip
      } else if (!public_ip) {
        public_ip = ip
      }
    }
    END {
      if (private_ip) print private_ip
      else if (public_ip) print public_ip
    }
  ')"
fi

if [[ -z "$listen_ip" ]]; then
  echo "没有找到可用的 IPv4 地址。网卡没有改动，tinyproxy 没有安装。SSH 保持连接。"
  ip -4 addr || true
  exit 1
fi

case "$listen_ip" in
  *[^-A-Za-z0-9._]*) die "监听地址不正确: $listen_ip" ;;
esac

if [[ -z "$panel_url" ]]; then
  die "缺少 --panel-url"
fi

if is_private_ip "$listen_ip"; then
  echo "选用内网地址: $listen_ip"
  allow_lines=$'Allow 10.0.0.0/8\nAllow 172.16.0.0/12\nAllow 192.168.0.0/16\nAllow 100.64.0.0/10'
else
  echo "监听公网 ${listen_ip}:${listen_port}。只转发到 443。"
  echo "请在云安全组放行入站 TCP ${listen_port}。"
  # Po0 reaches this host from its own public address, so a private-only
  # allow list would reject the connection. CONNECT stays limited to 443.
  allow_lines='Allow 0.0.0.0/0'
fi
apt-get update
apt-get install -y tinyproxy
cat >/etc/tinyproxy/tinyproxy.conf <<EOF
User tinyproxy
Group tinyproxy
Listen $listen_ip
Port $listen_port
Timeout 600
DefaultErrorFile "/usr/share/tinyproxy/default.html"
StatFile "/usr/share/tinyproxy/stats.html"
LogLevel Info
MaxClients 100
$allow_lines
ConnectPort 443
DisableViaHeader Yes
EOF
systemctl enable --now tinyproxy
systemctl restart tinyproxy
curl -fsS --max-time 15 "$panel_url/healthz"
echo
echo "出口代理: http://${listen_ip}:${listen_port}"
echo "把上面这一行填回面板的出口代理，再复制 Po0 命令。"
