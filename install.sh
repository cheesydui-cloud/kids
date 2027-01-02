#!/usr/bin/env bash
# kids 固定一键安装入口（URL 永不随版本变化）
#   bash <(curl -fsSL https://raw.githubusercontent.com/cheesydui-cloud/kids/main/install.sh)
# 需 root。很多 VPS 精简镜像没有 sudo，请直接用 root 跑上面这条，不要加 sudo。
# 默认始终安装 GitHub Releases 的 latest 二进制；可用 --release vX.Y.Z 钉死版本。
# 从 GitHub release 下载 nft-server / nft-agent 并配置 server / agent / tui / uninstall
# 用法：见 --help

set -euo pipefail

REPO="cheesydui-cloud/kids"
RELEASE="${NFTF_RELEASE:-latest}"
INSTALL_DIR="/usr/local/sbin"
SYSTEMD_DIR="/etc/systemd/system"
ETC_DIR="/etc/nft"
SCRIPT_PATH="$INSTALL_DIR/nft-upgrade"
GH_PROXY_FILE="$ETC_DIR/gh-proxy"
_update_tmp=""

# gh-proxy is a URL prefix concatenated in front of the full GitHub URL, e.g.
# https://gh-proxy.com/https://github.com/owner/repo/... . Empty = direct.
# Resolution order: --gh-proxy / NFTF_GH_PROXY env / persisted file. Persisting
# it means later self-upgrades (update / update-script / the upgrade wrapper)
# keep reaching GitHub through the same mirror without re-passing the flag.
GH_PROXY="${NFTF_GH_PROXY:-}"
GH_PROXY_EXPLICIT=""

normalize_gh_proxy() {
  if [[ -n "$GH_PROXY" && "$GH_PROXY" != */ ]]; then
    GH_PROXY="$GH_PROXY/"
  fi
}

# raw.githubusercontent base for the script itself (self / update-script).
script_url() {
  echo "${GH_PROXY}https://raw.githubusercontent.com/$REPO/main/install.sh"
}

write_daemon_unit() {
  local extra_args="${1:-}"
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
ExecStart=$INSTALL_DIR/nft-agent daemon$extra_args
# always: recover from hung/zombie processes (not just non-zero exits). A
# long-lived agent can stall without exiting after days of NAT aging or a
# half-open WS; on-failure would leave it offline forever.
Restart=always
RestartSec=3
# systemd-level hang detection: agent sd_notify WATCHDOG=1 roughly every
# WatchdogSec/2. A deadlocked process that never exits is killed and restarted.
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
}

write_server_unit() {
  local addr="${1:-:7788}"
  cat >"$SYSTEMD_DIR/nft-server.service" <<EOF
[Unit]
Description=nft web panel
Requires=nft-daemon.service
After=nft-daemon.service

[Service]
ExecStart=$INSTALL_DIR/nft-server --addr $addr
Restart=always
RestartSec=3
# Sandbox items that do not change deployment behaviour: the panel never
# needs new privileges or a shared /tmp. ProtectSystem/ProtectHome are
# deliberately NOT set — the panel writes its data directory, brand/docs
# assets and self-update binaries under its install/data paths.
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF
}

remove_legacy_units() {
  # Earlier releases installed three separate units (nft.service for
  # the standalone TUI apply path, nft-server.service for the panel, and
  # nft-agent.service for remote nodes). They are replaced by the
  # daemon-first layout above. Disable and remove any we find so systemctl
  # status reflects the new world.
  for unit in nft.service nft-server.service nft-agent.service; do
    if [[ -f "$SYSTEMD_DIR/$unit" ]]; then
      systemctl disable --now "$unit" 2>/dev/null || true
      rm -f "$SYSTEMD_DIR/$unit"
    fi
  done

  # The single-binary era shipped one `nft` that every unit invoked
  # via a subcommand. The split layout uses separate nft-server / nft-agent
  # binaries, so drop the stale combined binary to keep PATH from shadowing
  # them with a binary that no longer understands the new unit ExecStarts.
  rm -f "$INSTALL_DIR/nft"
}

# Detect what role is currently installed by reading systemd unit-files and
# the daemon unit ExecStart. Echoes a space-separated list of roles found
# (any of "server" "agent"), or nothing if only a baseline daemon-only TUI
# install exists. Caller is expected to dispatch into uninstall paths for
# each role echoed.
detect_existing_roles() {
  local roles=()
  if [[ -f "$SYSTEMD_DIR/nft-server.service" ]]; then
    roles+=(server)
  fi
  if [[ -f "$SYSTEMD_DIR/nft-daemon.service" ]] \
     && grep -q -- '--connect' "$SYSTEMD_DIR/nft-daemon.service"; then
    roles+=(agent)
  fi
  # Use an if-block (not `&&` short-circuit) so an empty array doesn't
  # make this function return non-zero, which would propagate into
  # `existing=$(detect_existing_roles)` and trip `set -e` silently.
  if [[ ${#roles[@]} -gt 0 ]]; then
    echo "${roles[*]}"
  fi
}

# When installing mode $new, clean up any conflicting old roles.
# The matrix:
#   tui    -> uninstall server, uninstall agent
#   server -> uninstall agent  (server unit gets rewritten in place)
#   agent  -> uninstall server (daemon unit gets rewritten with --connect)
# Re-installing the same role doesn't trigger cleanup.
switch_role_cleanup() {
  local new="$1"
  local existing
  existing="$(detect_existing_roles)"
  # Use explicit if-blocks (not `&&` short-circuit) — a case branch
  # ending in a failed `[[ … ]] && …` returns nonzero, which would make
  # this function return nonzero and trip `set -e` in the caller on a
  # fresh host where `existing` is empty.
  case "$new" in
    tui)
      if [[ "$existing" == *server* ]]; then do_uninstall server 0; fi
      if [[ "$existing" == *agent*  ]]; then do_uninstall agent  0; fi
      ;;
    server)
      if [[ "$existing" == *agent* ]]; then do_uninstall agent 0; fi
      ;;
    agent)
      if [[ "$existing" == *server* ]]; then do_uninstall server 0; fi
      ;;
  esac
}

# Inline uninstall implementation: target is server/agent/daemon, purge is 0/1.
# Called both from the top-level "mode=uninstall" path and from
# switch_role_cleanup (which always passes purge=0).
do_uninstall() {
  local target="$1"
  local purge="${2:-0}"
  case "$target" in
    server)
      systemctl disable --now nft-server.service 2>/dev/null || true
      rm -f "$SYSTEMD_DIR/nft-server.service"
      # The panel host's local node daemon runs nft-agent; the standalone
      # nft-server binary is panel-only, so it can go when the role does.
      rm -f "$INSTALL_DIR/nft-server"
      systemctl daemon-reload
      if [[ "$purge" -eq 1 ]]; then
        # Clear daemon's panel segment so leftover rules from server pushes
        # don't keep forwarding after the panel database is gone.
        curl -sf --unix-socket /var/run/nft.sock \
             -X POST -H 'Content-Type: application/json' \
             http://daemon/v1/ruleset/panel \
             -d '{"rules":[]}' >/dev/null 2>&1 \
          || echo "警告: 未能通过 daemon API 清 panel 段（daemon 可能已停）" >&2
        rm -f /var/lib/nft/panel.db \
              /var/lib/nft/panel.db-wal \
              /var/lib/nft/panel.db-shm
        ok "已卸载 server 角色 + 清 panel.db 与 daemon panel 段"
      else
        ok "已卸载 server 角色（daemon 保留；panel.db 与 daemon panel 段保留）"
      fi
      ;;
    agent)
      if [[ "$purge" -eq 1 ]]; then
        curl -sf --unix-socket /var/run/nft.sock \
             -X POST -H 'Content-Type: application/json' \
             http://daemon/v1/ruleset/panel \
             -d '{"rules":[]}' >/dev/null 2>&1 \
          || echo "警告: 未能通过 daemon API 清 panel 段（daemon 可能已停）" >&2
      else
        # Migrate panel segment back into tui segment so live forwards survive.
        curl -sf --unix-socket /var/run/nft.sock \
             -X POST http://daemon/v1/admin/demote-to-tui >/dev/null 2>&1 \
          || echo "警告: 未能通过 daemon API 降级 panel→tui 段（daemon 可能已停）" >&2
      fi
      write_daemon_unit ""
      rm -f /etc/nft/panel.token
      systemctl daemon-reload
      systemctl restart nft-daemon.service
      if [[ "$purge" -eq 1 ]]; then
        rm -rf /etc/nft/
        ok "已卸载 agent 角色 + 清 /etc/nft/ 与 daemon panel 段"
      else
        ok "已卸载 agent 角色（daemon 保留；panel 段已迁回 tui 段，token 文件已删）"
      fi
      ;;
    daemon)
      if systemctl is-active --quiet nft-server.service \
         || [[ -f "$SYSTEMD_DIR/nft-server.service" ]]; then
        die "请先卸载 server 角色：$0 uninstall server"
      fi
      systemctl disable --now nft-daemon.service 2>/dev/null || true
      rm -f "$SYSTEMD_DIR/nft-daemon.service"
      rm -f "$INSTALL_DIR/nft-agent"
      systemctl daemon-reload
      if [[ "$purge" -eq 1 ]]; then
        rm -rf /var/lib/nft/
        rm -f /etc/sysctl.d/99-nft.conf
        # Best-effort: drop the dedicated nftables table if still loaded.
        nft delete table ip nft_forward 2>/dev/null || true
        # Drop the system group only if it exists; ignore errors otherwise.
        if getent group nft >/dev/null; then
          groupdel nft 2>/dev/null || true
        fi
        ok "已卸载 daemon + 清 state.json / sysctl drop-in / nftables 表 / 系统组"
        echo "提示：如有 tc HTB 限速残留，请手动 tc qdisc del dev <iface> root" >&2
      else
        ok "已卸载 daemon（state.json 保留在 /var/lib/nft/）"
      fi
      ;;
    all)
      systemctl disable --now nft-server.service 2>/dev/null || true
      systemctl disable --now nft-daemon.service 2>/dev/null || true
      rm -f "$SYSTEMD_DIR/nft-server.service" \
            "$SYSTEMD_DIR/nft-daemon.service"
      rm -f "$INSTALL_DIR/nft-server" "$INSTALL_DIR/nft-agent" \
            "$INSTALL_DIR/nft-upgrade"
      systemctl daemon-reload
      nft delete table ip nft_forward 2>/dev/null || true
      rm -f /etc/sysctl.d/99-nft.conf
      rm -rf /etc/nft/
      # 保留 panel.db，清其他 state
      rm -f /var/lib/nft/state.json
      if getent group nft >/dev/null; then
        groupdel nft 2>/dev/null || true
      fi
      ok "已卸载所有角色（panel.db 保留在 /var/lib/nft/）"
      ;;
    *) die "未知卸载目标: $target" ;;
  esac
}

usage() {
  cat <<USAGE
kids 固定一键安装/卸载/升级脚本（nft-server 面板 + nft-agent 节点）
默认始终安装 GitHub Releases 的 latest，命令 URL 不随版本变化：

  bash <(curl -fsSL https://raw.githubusercontent.com/cheesydui-cloud/kids/main/install.sh)

用法:
  $0 [tui|server|agent|update|update-script|uninstall|reset-password] [选项]

模式:
  tui              单机 TUI（装 nft-agent；host daemon 已被自动安装为 systemd 服务）
  server           控制面板（装 nft-server + nft-agent；依赖 daemon；自动叠加安装）
  agent            受控节点（装 nft-agent；daemon 主动 dial panel WebSocket 反向纳管）
  update           拉二进制原子替换 + restart + 失败回滚（默认 latest，可 --release 指定版本）
  update-script    从 GitHub main 分支拉取最新 install.sh 覆盖本地升级脚本
  uninstall <角色> 卸载指定角色（server / agent / daemon / all）；daemon 单独卸载前请先卸 server/agent
  reset-password   重置面板 admin 密码（仅限装了 server 的机器；自动停/起 server）

选项 / 环境变量:
  --panel-url URL  (PANEL_URL)    agent 连向的 panel 地址（http(s)://… 或 ws(s)://…）
  --token TOKEN    (AGENT_TOKEN)   agent bearer token（agent 模式必填）
  --port-range R                   agent 占用的中继端口范围，格式 START-END（默认 10001-60000）
  --relay-host HOST                agent 数据面 IPv4 地址/域名声明，覆盖面板自动识别（双出口中转机场景）
  --relay-host-v6 HOST             agent 数据面 IPv6 地址声明，覆盖面板自动识别
  --addr ADDR      (PANEL_ADDR)    server 监听地址；默认 :7788
  --release VER    (NFTF_RELEASE)  GitHub release tag，默认 latest
  --gh-proxy PFX   (NFTF_GH_PROXY) GitHub 镜像前缀（如 https://gh-proxy.com/）；
                                   留空 = 直连。安装时持久化，后续自升级自动沿用
  --purge                          uninstall 模式专用：按角色 scope 清残留数据
  --password PW                    reset-password 模式：新密码（缺省则交互输入或随机生成）
  --insecure       (NFTF_ALLOW_INSECURE) 允许明文 http/ws 控制信道（有 RCE 风险，仅本地测试）
  -h, --help                       显示此帮助

二进制:
  nft-server  面板（web 前端 embed + sqlite + chi）；装于 $INSTALL_DIR/nft-server
  nft-agent   节点（daemon + TUI）；装于 $INSTALL_DIR/nft-agent
              daemon: nft-agent daemon [--connect …]；TUI: nft-agent

示例:
  $0                                # 交互式（需 root；精简系统没有 sudo 时直接跑）
  $0 server --addr :9000            # 自定义面板端口
  $0 agent --panel-url https://panel.example.com --token abc...  # 远程节点
  $0 agent --panel-url https://panel.example.com --token abc... --gh-proxy https://gh-proxy.com/
  $0 update                         # 拉 latest 二进制升级
  $0 update --release v0.40.0       # 升级到指定版本
  $0 update-script                  # 更新本地升级脚本（不动二进制）
  $0 uninstall server               # 仅卸面板，保留 daemon
  $0 uninstall daemon --purge       # 完整擦除 daemon 残留
  $0 reset-password                 # 交互重置面板 admin 密码
  nft-upgrade                       # 等效于 $0 update（安装后可用）
USAGE
}

die() { echo "错误: $*" >&2; exit 1; }
note() { printf '\033[36m%s\033[0m\n' "$*"; }
ok()   { printf '\033[32m%s\033[0m\n' "$*"; }
warn() { printf '\033[33m警告: %s\033[0m\n' "$*" >&2; }
require_val() {
  if [[ -z "${2:-}" || "${2:-}" == --* ]]; then
    die "$1 需要值（是否漏写了？）"
  fi
}

# Persist the chosen gh-proxy so later self-upgrades reuse it. Empty value
# leaves an empty file (treated as "direct"), keeping a single source of truth.
persist_gh_proxy() {
  mkdir -p "$ETC_DIR"
  printf '%s' "$GH_PROXY" >"$GH_PROXY_FILE"
}

# looks_like_installer sanity-checks a freshly downloaded install.sh before it
# replaces the root-run script. It rejects HTML error pages, truncated bodies,
# and other garbage a proxy/CDN might return. This is NOT full integrity — a
# malicious mirror could still serve a valid-looking script — but it stops the
# common failure mode of installing non-script content as an executable.
looks_like_installer() {
  local f="$1"
  [[ -s "$f" ]] || return 1
  head -1 "$f" | grep -q '^#!' || return 1
  grep -q 'nft' "$f" || return 1
  grep -q 'tui|server|agent' "$f" || return 1
  return 0
}

persist_script() {
  # Use a private temp dir so this still works after the binary cache ($tmp)
  # has already been wiped. Never write into a deleted/empty $tmp.
  local stmp
  stmp="$(mktemp -d)"
  if curl -fsSL "$(script_url)" -o "$stmp/upgrade.sh" 2>/dev/null; then
    if looks_like_installer "$stmp/upgrade.sh"; then
      install -m 0755 "$stmp/upgrade.sh" "$SCRIPT_PATH"
      note "升级脚本已保存到 $SCRIPT_PATH（后续升级: nft-upgrade）"
    else
      warn "下载的 install.sh 内容异常（疑似错误页/截断），已跳过保存升级脚本"
    fi
  fi
  rm -rf "$stmp"
  note "已清除升级脚本下载缓存"
}

do_update_script() {
  local stmp surl
  surl="$(script_url)"
  stmp="$(mktemp -d)"
  note "下载最新 install.sh ..."
  curl -fsSL "$surl" -o "$stmp/upgrade.sh" \
    || { rm -rf "$stmp"; die "下载失败: $surl"; }
  if ! looks_like_installer "$stmp/upgrade.sh"; then
    rm -rf "$stmp"
    die "下载的 install.sh 内容异常（疑似错误页/截断），拒绝覆盖 $SCRIPT_PATH"
  fi
  install -m 0755 "$stmp/upgrade.sh" "$SCRIPT_PATH"
  note "清除临时下载 $stmp ..."
  rm -rf "$stmp"
  note "已清除临时目录: $stmp"
  cleanup_bootstrap_script
  ok "升级脚本已更新: $SCRIPT_PATH"
}

# One-shot bootstrap cleanup: when the operator ran a downloaded install.sh
# (curl | bash, or a temp copy under /tmp), remove that file after a successful
# install/update so leftover scripts don't sit on the VPS. Never touch the
# persisted upgrade wrapper at $SCRIPT_PATH (/usr/local/sbin/nft-upgrade).
cleanup_bootstrap_script() {
  local self=""
  if [[ -n "${BASH_SOURCE[0]:-}" ]]; then
    self="${BASH_SOURCE[0]}"
  elif [[ -n "${0:-}" && "$0" != "bash" && "$0" != "-bash" && "$0" != "sh" ]]; then
    self="$0"
  fi
  [[ -n "$self" && -f "$self" ]] || return 0
  local abs="$self"
  if command -v realpath >/dev/null 2>&1; then
    abs="$(realpath "$self" 2>/dev/null || echo "$self")"
  elif [[ "$self" != /* ]]; then
    abs="$(pwd)/$self"
  fi
  if [[ "$abs" == "$SCRIPT_PATH" || "$abs" == "$ETC_DIR"/* ]]; then
    return 0
  fi
  case "$abs" in
    /tmp/*|/var/tmp/*|/dev/shm/*)
      rm -f -- "$abs" 2>/dev/null && note "已清除临时安装脚本: $abs" || true
      ;;
    */install.sh|*/install-*.sh)
      if [[ "$abs" != /usr/* && "$abs" != /bin/* && "$abs" != /sbin/* && "$abs" != /lib/* ]]; then
        rm -f -- "$abs" 2>/dev/null && note "已清除安装脚本: $abs" || true
      fi
      ;;
  esac
}

# Resolve "latest" to the concrete tag so identity files record a real version
# rather than the moving "latest" alias. Falls back to "latest" only if every
# method fails (e.g. restricted network without a proxy set).
# Official GitHub is tried first: a cached gh-proxy redirect can still point at
# an older tag after a new release is published.
resolve_release_tag() {
  if [[ "$RELEASE" != "latest" ]]; then
    echo "$RELEASE"
    return 0
  fi
  local resolved src
  local apis=(
    "https://api.github.com/repos/$REPO/releases/latest"
  )
  local pages=(
    "https://github.com/$REPO/releases/latest"
  )
  if [[ -n "$GH_PROXY" ]]; then
    apis+=("${GH_PROXY}https://api.github.com/repos/$REPO/releases/latest")
    pages+=("${GH_PROXY}https://github.com/$REPO/releases/latest")
  fi
  for src in "${apis[@]}"; do
    resolved="$(curl -fsSL --max-time 10 "$src" 2>/dev/null \
                | sed -n 's/.*"tag_name":[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)"
    if [[ "$resolved" == v* ]]; then
      echo "$resolved"
      return 0
    fi
  done
  for src in "${pages[@]}"; do
    resolved="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$src" 2>/dev/null \
                | sed -n 's#.*/releases/tag/##p' | tr -d '\r\n')"
    if [[ "$resolved" == v* ]]; then
      echo "$resolved"
      return 0
    fi
  done

  echo "latest"
}

# Binaries and SHA256SUMS must come from the same concrete tag. Using
# /releases/latest/download for files while resolve_release_tag() reports an
# older cached tag makes sha256 fail (old sums vs new bytes).
release_download_base() {
  local tag="${1:-}"
  if [[ -n "${NFTF_RELEASE_BASE_URL:-}" ]]; then
    echo "$NFTF_RELEASE_BASE_URL"
    return 0
  fi
  if [[ -z "$tag" ]]; then
    tag="$(resolve_release_tag)"
  fi
  if [[ "$tag" == "latest" ]]; then
    echo "${GH_PROXY}https://github.com/$REPO/releases/latest/download"
  else
    echo "${GH_PROXY}https://github.com/$REPO/releases/download/$tag"
  fi
}

# Write the nft-agent identity files consumed by the daemon's first hello so the
# panel knows which version/sha the node is running before the daemon self-
# computes its sha. MUST run on every install and every upgrade path that lays
# down an nft-agent binary; missing it leaves a node misreporting its identity.
#   $1 = version label, $2 = sha256 hex of the installed nft-agent binary
write_agent_identity() {
  local version="$1" sha="$2"
  mkdir -p "$ETC_DIR"
  printf '%s' "$version" >"$ETC_DIR/agent.version"
  printf '%s' "$sha" >"$ETC_DIR/agent.sha"
}

# HOST_GOARCH is linux GOARCH for this machine (amd64 / arm64).
HOST_GOARCH=""

detect_arch() {
  local m
  m="$(uname -m)"
  case "$m" in
    x86_64|amd64) HOST_GOARCH=amd64 ;;
    aarch64|arm64) HOST_GOARCH=arm64 ;;
    *) die "不支持的架构: $m（当前提供 linux/amd64 与 linux/arm64）" ;;
  esac
}

# Release assets are named nft-{server,agent}-linux-$GOARCH. Older v0.1.0
# published unsuffixed names; try those as a last-resort fallback on amd64.
asset_candidates() {
  local kind="$1"
  echo "${kind}-linux-${HOST_GOARCH}"
  if [[ "$HOST_GOARCH" == "amd64" ]]; then
    echo "$kind"
  fi
}

ensure_runtime_deps() {
  local need=()
  command -v curl >/dev/null 2>&1 || need+=(curl)
  command -v nft >/dev/null 2>&1 || need+=(nftables)
  command -v tc >/dev/null 2>&1 || need+=(iproute2)
  command -v systemctl >/dev/null 2>&1 || die "需要 systemd（未找到 systemctl）"
  [[ ${#need[@]} -eq 0 ]] && return 0
  if command -v apt-get >/dev/null 2>&1; then
    note "安装缺失依赖: ${need[*]}"
    DEBIAN_FRONTEND=noninteractive apt-get update -qq
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${need[@]}" \
      || die "自动安装依赖失败: ${need[*]}"
    return 0
  fi
  die "缺少依赖: ${need[*]}。请先用系统包管理器安装后再跑本脚本"
}

# Resumable download: dl_resume <url> <dest> [extra curl args...]
#
# Domestic links to the overseas panel/release CDN reset mid-transfer all
# the time (observed: HTTP/2 stream cut at 15.4%, then the old one-shot
# curl died and the install was stuck forever). Two ingredients make the
# download survive that:
#   --http1.1  avoids the HTTP/2 stream-reset failure mode entirely;
#   -C -       resumes from the bytes already on disk.
# The retry loop must live HERE, not in curl: curl's own --retry restarts
# every attempt at byte 0 even with -C - (verified against a mock server
# that cuts the first transfer — all 11 internal retries sent no Range
# header), while a FRESH curl invocation stats the existing file and
# sends Range. So: up to 10 fresh invocations, 3s apart, any error
# retried — same coverage --retry-all-errors was meant to give, except
# progress is never thrown away.
# Resume is only safe because every caller SHA256-verifies the result:
# if the pre-existing bytes were a stale/corrupt prefix, the hash check
# fails and the caller deletes the file and re-downloads from scratch.
dl_resume() {
  local url="$1" dest="$2"
  shift 2
  local attempt
  for attempt in 1 2 3 4 5 6 7 8 9 10; do
    if curl -fL --http1.1 -C - --connect-timeout 20 --progress-bar \
        "$@" "$url" -o "$dest"; then
      return 0
    fi
    if [[ "$attempt" -lt 10 ]]; then
      echo "    下载中断（第 ${attempt} 次尝试），3 秒后断点续传…" >&2
      sleep 3
    fi
  done
  return 1
}

# dl_clean removes a download target and every partial-state side file
# the download engines may have left for it, so a "re-download from
# scratch" really starts at byte 0 for BOTH engines.
dl_clean() {
  rm -f "$1" "$1.part" "$1.part.aria2" "$1.aria2"
}

# --- v0.25.22: aria2 multi-connection preference -------------------------
# dl_resume fixed correctness (a cut transfer now finishes), but a
# single curl stream is still bounded by per-connection throttling on
# the cross-border path — the panel is overseas, the nodes are domestic,
# and one TCP stream gets a trickle. aria2c opens 8 parallel Range
# streams against the same URL, which multiplies real throughput on
# such links. It is strictly an accelerator:
#   - no aria2c on the box → try ONE tolerant apt install (never die);
#   - aria2c ran but failed → fall back to dl_resume untouched.
# aria2 partials live in "<dest>.part" (+ its .aria2 control file) so
# they never share offsets with curl's resume file at <dest> itself —
# the two engines' partial state stays fully separate, and the SHA256
# verification every caller performs remains the final arbiter.
ARIA2C=""
_ARIA2_TRIED=0

ensure_aria2() {
  if [[ "$_ARIA2_TRIED" -eq 1 ]]; then
    return 0
  fi
  _ARIA2_TRIED=1
  if command -v aria2c >/dev/null 2>&1; then
    ARIA2C="aria2c"
    return 0
  fi
  if command -v apt-get >/dev/null 2>&1; then
    note "    尝试安装 aria2 加速下载（装不上自动改用 curl 续传）" >&2
    DEBIAN_FRONTEND=noninteractive apt-get install -y \
      --no-install-recommends aria2 >/dev/null 2>&1 || true
    if ! command -v aria2c >/dev/null 2>&1; then
      DEBIAN_FRONTEND=noninteractive apt-get update -qq >/dev/null 2>&1 || true
      DEBIAN_FRONTEND=noninteractive apt-get install -y \
        --no-install-recommends aria2 >/dev/null 2>&1 || true
    fi
  fi
  if command -v aria2c >/dev/null 2>&1; then
    ARIA2C="aria2c"
  fi
  return 0
}

dl_aria2() {
  local url="$1" dest="$2"
  local dir base
  dir="$(dirname "$dest")"
  base="$(basename "$dest")"
  # --min-split-size=1M matters: aria2's 20M default would give a
  # ~15MB binary a single stream no matter what -x/-s say.
  "$ARIA2C" -x 8 -s 8 -c --retry-wait=3 --max-tries=10 \
    --connect-timeout=20 --min-split-size=1M --file-allocation=none \
    --console-log-level=warn \
    -d "$dir" -o "$base.part" "$url" >&2 || return 1
  [[ -f "$dest.part" ]] || return 1
  mv -f "$dest.part" "$dest"
}

# dl_best <url> <dest> [extra curl args...]: aria2 multi-connection
# when usable, dl_resume otherwise. Extra args only reach the curl
# fallback (aria2 has no use for curl's -D header dumps; callers that
# need response headers probe them separately).
dl_best() {
  local url="$1" dest="$2"
  shift 2
  ensure_aria2
  if [[ -n "$ARIA2C" ]]; then
    if dl_aria2 "$url" "$dest"; then
      return 0
    fi
    note "    aria2 下载失败，改用 curl 断点续传" >&2
  fi
  dl_resume "$url" "$dest" "$@"
}

# Verify dest against SHA256SUMS for $asset. dest may be renamed (we always
# save as nft-agent / nft-server); compare hashes by the published asset name.
# Echoes the file sha256 hex. Returns 1 (instead of dying) on a checksum
# mismatch so the caller can delete the file and re-download from scratch
# once — a resumed download can splice onto stale bytes, and only a full
# re-download distinguishes "bad splice" from "bad source". Structural
# problems (no file, no SHA256SUMS entry, strict mode without SHA256SUMS)
# still die immediately.
verify_asset() {
  local base="$1" asset="$2" dest="$3" strictness="${4:-strict}"
  local ddir expected actual
  ddir="$(dirname "$dest")"
  [[ -f "$dest" ]] || die "下载结果不存在: $dest"
  if curl -fLs --retry 5 --retry-delay 2 --connect-timeout 20 \
      "$base/SHA256SUMS" -o "$ddir/SHA256SUMS" 2>/dev/null; then
    expected="$(awk -v a="$asset" '$2 == a { print $1; exit }' "$ddir/SHA256SUMS")"
    if [[ -z "$expected" ]]; then
      die "SHA256SUMS 中没有 $asset"
    fi
    actual="$(sha256sum "$dest" | awk '{print $1}')"
    if [[ "$actual" != "$expected" ]]; then
      echo "    sha256 校验失败: $asset（期望 ${expected:0:12}…，实际 ${actual:0:12}…）" >&2
      return 1
    fi
  elif [[ "$strictness" == "strict" ]]; then
    die "未取到 SHA256SUMS：必须强校验，拒绝裸跑（检查网络/代理或稍后重试）"
  else
    echo "    (SHA256SUMS 不可用，跳过校验)" >&2
  fi
  sha256sum "$dest" | awk '{print $1}'
}

# Download one release asset through the proxy and strong-verify it.
# A checksum failure after a resumed download may mean the resume spliced
# onto stale bytes: delete and re-download from scratch ONCE before
# giving up — never install a file that failed verification.
fetch_and_verify() {
  local base="$1" asset="$2" dest="$3" strictness="${4:-strict}"
  local try
  for try in 1 2; do
    if [[ "$try" -eq 2 ]]; then
      echo "    校验未过，删除 $asset 后全量重下一次" >&2
      dl_clean "$dest"
    fi
    dl_best "$base/$asset" "$dest" \
      || die "下载失败: $base/$asset"
    if verify_asset "$base" "$asset" "$dest" "$strictness"; then
      return 0
    fi
  done
  die "sha256 校验失败（全量重下后仍不过）: $asset"
}

# Agent install: pull nft-agent from the panel itself. Nodes that can reach
# the panel never need GitHub (or gh-proxy). Echoes the file sha256 hex.
#
# v0.25.22: ask the panel for the gzip variant (?gz=1). The panel then
# answers with X-SHA256 = hash of the GZIPPED bytes (what actually
# crosses the wire) and X-Raw-SHA256 = hash of the raw binary. The gz is
# pulled with dl_best (aria2 multi-connection when available, curl
# resume otherwise — resume offsets track the gz stream), verified
# against the gz hash, gunzipped, and the raw binary verified against
# the raw hash before its sha is echoed for the identity files. Panels
# too old for the variant ignore the parameter and serve the raw binary
# with no X-Raw-SHA256; the HEAD probe below detects that from the
# headers and the legacy raw path handles it unchanged.
download_agent_from_panel() {
  local dest="$1" panel="$2"
  local hdr size want actual ver
  hdr="$(dirname "$dest")/agent.hdr"
  case "$panel" in
    https://*|http://*) ;;
    ws://*) panel="http://${panel#ws://}" ;;
    wss://*) panel="https://${panel#wss://}" ;;
    *) panel="http://$panel" ;;
  esac
  panel="${panel%/}"
  local raw_url="$panel/v1/binary?arch=$HOST_GOARCH"
  local gz_url="$raw_url&gz=1"

  # Probe the variant's headers first (HEAD — no body bytes): whether
  # this panel speaks gz is known before the big download starts.
  local gz_want="" raw_want=""
  if curl -fsSI --http1.1 --connect-timeout 20 -o /dev/null "$gz_url" -D "$hdr" 2>/dev/null; then
    gz_want="$(awk 'BEGIN{IGNORECASE=1} /^X-SHA256:/{print $2}' "$hdr" | tr -d '\r' | tail -1)"
    raw_want="$(awk 'BEGIN{IGNORECASE=1} /^X-Raw-SHA256:/{print $2}' "$hdr" | tr -d '\r' | tail -1)"
    ver="$(awk 'BEGIN{IGNORECASE=1} /^X-Agent-Version:/{print $2}' "$hdr" | tr -d '\r' | tail -1)"
  fi

  if [[ -n "$raw_want" && -n "$gz_want" ]] && command -v gzip >/dev/null 2>&1; then
    note "    从面板下载 $gz_url" >&2
    local gzdest="$dest.gz" gz_actual
    local try
    for try in 1 2; do
      if [[ "$try" -eq 2 ]]; then
        echo "    校验未过，删除后全量重下一次" >&2
        dl_clean "$gzdest"
        rm -f "$dest"
      fi
      dl_best "$gz_url" "$gzdest" \
        || die "从面板下载 nft-agent 失败（请确认本机能访问面板，且面板已升级到 v0.1.4+）"
      gz_actual="$(sha256sum "$gzdest" | awk '{print $1}')"
      if [[ "$gz_actual" != "$gz_want" ]]; then
        if [[ "$try" -eq 2 ]]; then
          die "gz sha256 校验失败: 面板声明 ${gz_want:0:12}…，实际 ${gz_actual:0:12}…"
        fi
        echo "    gz sha256 校验失败: 面板声明 ${gz_want:0:12}…，实际 ${gz_actual:0:12}…" >&2
        continue
      fi
      gzip -dc "$gzdest" > "$dest" \
        || die "解压面板返回的 gz 失败"
      size="$(wc -c < "$dest" | tr -d ' ')"
      if [[ -z "$size" || "$size" -lt 1048576 ]]; then
        die "面板返回的不是 agent 二进制（${size:-0} bytes）。请先升级面板后再装节点"
      fi
      actual="$(sha256sum "$dest" | awk '{print $1}')"
      if [[ "$actual" == "$raw_want" ]]; then
        rm -f "$gzdest"
        break
      fi
      if [[ "$try" -eq 2 ]]; then
        die "sha256 校验失败: 面板声明 ${raw_want:0:12}…，实际 ${actual:0:12}…"
      fi
      echo "    sha256 校验失败: 面板声明 ${raw_want:0:12}…，实际 ${actual:0:12}…" >&2
    done
    if [[ -n "$ver" ]]; then
      release_tag="$ver"
    fi
    echo "$actual"
    return 0
  fi

  # Legacy path (panel without the gz variant, or no local gzip):
  # raw binary, headers captured during the download itself. A failed
  # check after a resumed download may mean the resume spliced onto
  # stale bytes — delete and re-download from scratch ONCE, and never
  # install a file that failed verification.
  note "    从面板下载 $raw_url" >&2
  local try
  for try in 1 2; do
    if [[ "$try" -eq 2 ]]; then
      echo "    校验未过，删除后全量重下一次" >&2
      dl_clean "$dest"
    fi
    dl_best "$raw_url" "$dest" -D "$hdr" \
      || die "从面板下载 nft-agent 失败（请确认本机能访问面板，且面板已升级到 v0.1.4+）"
    # aria2 ignores curl's -D; if the HEAD probe also failed there may
    # be no header file at all — the checks below tolerate empty values.
    [[ -f "$hdr" ]] || : > "$hdr"
    size="$(wc -c < "$dest" | tr -d ' ')"
    if [[ -z "$size" || "$size" -lt 1048576 ]]; then
      die "面板返回的不是 agent 二进制（${size:-0} bytes）。请先升级面板后再装节点"
    fi
    want="$(awk 'BEGIN{IGNORECASE=1} /^X-SHA256:/{print $2}' "$hdr" | tr -d '\r' | tail -1)"
    actual="$(sha256sum "$dest" | awk '{print $1}')"
    if [[ -z "$want" || "$actual" == "$want" ]]; then
      break
    fi
    if [[ "$try" -eq 2 ]]; then
      die "sha256 校验失败: 面板声明 ${want:0:12}…，实际 ${actual:0:12}…"
    fi
    echo "    sha256 校验失败: 面板声明 ${want:0:12}…，实际 ${actual:0:12}…" >&2
  done
  ver="$(awk 'BEGIN{IGNORECASE=1} /^X-Agent-Version:/{print $2}' "$hdr" | tr -d '\r' | tail -1)"
  if [[ -n "$ver" ]]; then
    release_tag="$ver"
  fi
  echo "$actual"
}

# Download nft-server / nft-agent for this host arch, trying suffixed names first.
download_role_binary() {
  local base="$1" kind="$2" dest="$3"
  local name size try
  for name in $(asset_candidates "$kind"); do
    note "    尝试 $name ..." >&2
    # A checksum failure after a resumed download may be a splice onto
    # stale bytes: delete and re-download from scratch once (try 2)
    # before giving up on this candidate — and never install a file
    # that failed verification.
    for try in 1 2; do
      dl_clean "$dest"
      if ! dl_best "$base/$name" "$dest"; then
        break
      fi
      size="$(wc -c < "$dest" | tr -d ' ')"
      # Proxies sometimes return 200 + HTML; real binaries are several MB.
      if [[ -z "$size" || "$size" -lt 1048576 ]]; then
        echo "    $name 体积异常 (${size:-0} bytes)，换下一个候选" >&2
        rm -f "$dest"
        break
      fi
      if verify_asset "$base" "$name" "$dest" strict; then
        return 0
      fi
      if [[ "$try" -eq 2 ]]; then
        die "sha256 校验失败（全量重下后仍不过）: $name"
      fi
      echo "    $name 校验未过，删除后全量重下一次" >&2
    done
  done
  die "下载失败: 未找到 $kind（linux-$HOST_GOARCH）。请确认已发布对应架构的 release 产物"
}

rollback_update() {
  echo "update 失败，回滚到旧二进制" >&2
  for bin in nft-server nft-agent; do
    if [[ -f "$INSTALL_DIR/$bin.bak" ]]; then
      mv -f "$INSTALL_DIR/$bin.bak" "$INSTALL_DIR/$bin"
    fi
  done
  systemctl reset-failed nft-daemon.service 2>/dev/null || true
  systemctl restart nft-daemon.service 2>/dev/null || true
  if [[ -f "$SYSTEMD_DIR/nft-server.service" ]]; then
    systemctl restart nft-server.service 2>/dev/null || true
  fi
  exit 1
}

do_update() {
  # ---- 前置探测 ----
  # Probe the unit file write_daemon_unit actually writes, not
  # `systemctl list-unit-files`: its column layout varies across systemd
  # versions and can fail to match an installed unit, falsely reporting a
  # working install as missing.
  [[ -f "$SYSTEMD_DIR/nft-daemon.service" ]] \
    || die "未安装：nft-daemon.service 不存在；请先 install.sh tui/server/agent"
  [[ -x "$INSTALL_DIR/nft-agent" ]] \
    || die "未安装：$INSTALL_DIR/nft-agent 不存在；请先 install.sh tui/server/agent"

  # A server install always carries nft-server alongside nft-agent; pull both
  # so the panel and its local node daemon advance in lockstep.
  local want_server=0
  [[ -f "$SYSTEMD_DIR/nft-server.service" ]] && want_server=1

  # ---- 下载到 tmp ----
  _update_tmp="$(mktemp -d)"
  trap 'rm -rf "$_update_tmp"' EXIT

  local tag agent_sha
  tag="$(resolve_release_tag)"
  if [[ -z "${NFTF_RELEASE_BASE_URL:-}" ]]; then
    base="$(release_download_base "$tag")"
  fi

  note "[1/5] 下载二进制 ($tag / linux-$HOST_GOARCH) ..."
  agent_sha="$(download_role_binary "$base" nft-agent "$_update_tmp/nft-agent")"
  if [[ "$want_server" -eq 1 ]]; then
    download_role_binary "$base" nft-server "$_update_tmp/nft-server" >/dev/null
  fi

  # No product-side arch probe here. The host arch is already gated by the
  # uname -m check before any mode runs, and the sha256 above pins this
  # download to the published amd64 asset byte-for-byte — together those
  # already guarantee the binary's architecture. Whether the binary can
  # actually run is proven by the post-install health-check (a daemon that
  # fails to start rolls the swap back automatically).

  # ---- 备份旧二进制 ----
  note "[2/5] 备份旧二进制到 $INSTALL_DIR/*.bak ..."
  cp -a "$INSTALL_DIR/nft-agent" "$INSTALL_DIR/nft-agent.bak"
  if [[ "$want_server" -eq 1 && -x "$INSTALL_DIR/nft-server" ]]; then
    cp -a "$INSTALL_DIR/nft-server" "$INSTALL_DIR/nft-server.bak"
  fi
  trap 'rm -rf "$_update_tmp"; rollback_update' ERR INT TERM

  # ---- 原子替换 ----
  note "[3/5] 原子替换二进制 ..."
  mkdir -p "$INSTALL_DIR"
  install -m 0755 "$_update_tmp/nft-agent" "$INSTALL_DIR/nft-agent"
  if [[ "$want_server" -eq 1 ]]; then
    install -m 0755 "$_update_tmp/nft-server" "$INSTALL_DIR/nft-server"
  fi
  # Record the freshly-installed nft-agent identity on this upgrade path too.
  write_agent_identity "$tag" "$agent_sha"

  # ---- 重启 unit ----
  note "[4/5] 重启 daemon (+ server, if present) ..."
  systemctl daemon-reload
  # A unit already in the failed state ignores restart until this clears it.
  systemctl reset-failed nft-daemon.service || true
  systemctl restart nft-daemon.service
  if [[ "$want_server" -eq 1 ]]; then
    systemctl restart nft-server.service
  fi

  # ---- health-check 10 秒预算 ----
  note "[5/5] health-check (10s) ..."
  local i ok_count=0
  for i in $(seq 1 10); do
    if systemctl is-active --quiet nft-daemon.service \
       && curl -sf --unix-socket /var/run/nft.sock \
               http://daemon/v1/health 2>/dev/null \
          | grep -q '"ok":true'; then
      ok_count=1
      break
    fi
    sleep 1
  done
  [[ "$ok_count" -eq 1 ]] || rollback_update

  # ---- 成功收尾 ----
  note "清除临时下载与备份 ..."
  trap - ERR INT TERM
  if [[ -n "${_update_tmp:-}" && -d "$_update_tmp" ]]; then
    rm -rf "$_update_tmp"
    note "已清除临时目录: $_update_tmp"
  fi
  _update_tmp=""
  trap - EXIT
  rm -f "$INSTALL_DIR/nft-agent.bak" "$INSTALL_DIR/nft-server.bak"
  note "已清除 $INSTALL_DIR/*.bak"
  cleanup_bootstrap_script
  ok "===== Update 完成 ====="
  echo "版本标签:       $tag"
  echo "nft-agent sha256: $agent_sha"
  echo "建议查看启动日志: journalctl -u nft-daemon.service --since '1 minute ago'"
}

gen_password() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 12
  else
    head -c 18 /dev/urandom | od -An -tx1 | tr -d ' \n'
  fi
}

do_reset_password() {
  local db="/var/lib/nft/panel.db"
  [[ -x "$INSTALL_DIR/nft-server" ]] \
    || die "未安装：$INSTALL_DIR/nft-server 不存在；reset-password 仅适用于装了 server 的机器"
  [[ -f "$db" ]] \
    || die "未找到面板数据库 $db；本机似乎未安装 server 角色"

  # 取新密码：--password 优先；否则交互输入两次；直接回车或无 TTY 则随机生成。
  local pw="${RESET_PW:-}" pw2="" generated=0
  if [[ -z "$pw" && -t 0 ]]; then
    read -rsp "输入新的 admin 密码（直接回车=随机生成）: " pw; echo
    if [[ -n "$pw" ]]; then
      read -rsp "再次输入确认: " pw2; echo
      [[ "$pw" == "$pw2" ]] || die "两次输入不一致"
    fi
  fi
  if [[ -z "$pw" ]]; then
    pw="$(gen_password)"
    generated=1
  fi
  [[ "${#pw}" -ge 6 ]] || die "密码至少 6 位"

  # 停 server → 重置 → 重启；daemon 不动，转发不中断。
  local had_server=0
  if [[ -f "$SYSTEMD_DIR/nft-server.service" ]]; then
    had_server=1
    note "停止 nft-server.service ..."
    systemctl stop nft-server.service 2>/dev/null || true
  fi

  note "重置 admin 密码 ..."
  if ! "$INSTALL_DIR/nft-server" --reset-admin-password "$pw" --db "$db"; then
    if [[ "$had_server" -eq 1 ]]; then
      systemctl start nft-server.service 2>/dev/null || true
    fi
    die "重置失败（admin 账号不存在？见上方错误）"
  fi

  if [[ "$had_server" -eq 1 ]]; then
    note "重启 nft-server.service ..."
    systemctl start nft-server.service
  fi

  ok "===== 已重置 admin 密码 ====="
  echo "登录用户名: admin"
  if [[ "$generated" -eq 1 ]]; then
    echo "新密码（随机生成，请妥善保存）: $pw"
  fi
  echo "旧会话已全部失效，请用新密码重新登录。"
}

# 当以 nft-upgrade 调用时，默认 update 模式
if [[ "$(basename "$0")" == "nft-upgrade" && $# -eq 0 ]]; then
  set -- update
fi

# 参数解析（--help 不需要 root）
mode=""
panel_url=""
token=""
port_range=""
relay_host=""
relay_host_v6=""
addr=""
purge=0
RESET_PW=""
allow_insecure="${NFTF_ALLOW_INSECURE:-}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    tui|server|agent|update|update-script|uninstall|reset-password)
      if [[ -z "$mode" ]]; then
        mode="$1"
      elif [[ "$mode" == "uninstall" ]]; then
        UNINSTALL_TARGET="$1"
      else
        die "未知参数: $1"
      fi
      shift ;;
    daemon|all)
      if [[ "$mode" == "uninstall" ]]; then UNINSTALL_TARGET="$1"; shift; continue; fi
      die "未知参数: $1" ;;
    --panel-url) require_val --panel-url "${2:-}"; panel_url="$2"; shift 2 ;;
    --panel-url=*) panel_url="${1#*=}"; shift ;;
    --token) require_val --token "${2:-}"; token="$2"; shift 2 ;;
    --token=*) token="${1#*=}"; shift ;;
    --port-range) require_val --port-range "${2:-}"; port_range="$2"; shift 2 ;;
    --port-range=*) port_range="${1#*=}"; shift ;;
    --relay-host) require_val --relay-host "${2:-}"; relay_host="$2"; shift 2 ;;
    --relay-host=*) relay_host="${1#*=}"; shift ;;
    --relay-host-v6) require_val --relay-host-v6 "${2:-}"; relay_host_v6="$2"; shift 2 ;;
    --relay-host-v6=*) relay_host_v6="${1#*=}"; shift ;;
    --addr) require_val --addr "${2:-}"; addr="$2"; shift 2 ;;
    --addr=*) addr="${1#*=}"; shift ;;
    --release) require_val --release "${2:-}"; RELEASE="$2"; RELEASE_EXPLICIT=1; shift 2 ;;
    --release=*) RELEASE="${1#*=}"; RELEASE_EXPLICIT=1; shift ;;
    --gh-proxy) require_val --gh-proxy "${2:-}"; GH_PROXY="$2"; GH_PROXY_EXPLICIT=1; shift 2 ;;
    --gh-proxy=*) GH_PROXY="${1#*=}"; GH_PROXY_EXPLICIT=1; shift ;;
    --purge) purge=1; shift ;;
    --insecure) allow_insecure=1; shift ;;
    --password) require_val --password "${2:-}"; RESET_PW="$2"; shift 2 ;;
    --password=*) RESET_PW="${1#*=}"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "未知参数: $1（用 --help 查看用法）" ;;
  esac
done

# Fall back to the persisted proxy when neither flag nor env supplied one, so
# self-upgrades (and the upgrade wrapper) keep using the mirror chosen at
# install time. NFTF_GH_PROXY env still seeds GH_PROXY above; only consult the
# file when nothing explicit was given.
if [[ -z "$GH_PROXY_EXPLICIT" && -z "${NFTF_GH_PROXY:-}" && -f "$GH_PROXY_FILE" ]]; then
  GH_PROXY="$(cat "$GH_PROXY_FILE" 2>/dev/null || true)"
fi
normalize_gh_proxy

[[ $EUID -eq 0 ]] || die "请以 root 运行。精简系统往往没有 sudo，直接 root 执行即可：bash $0 ..."

detect_arch

# Mode selection (interactive when no TTY arg).
if [[ -z "$mode" ]]; then
  [[ -t 0 ]] || die "未指定模式。管道用法: curl ... | bash -s <tui|server|agent>；详见 --help"
  echo "请选择安装模式:"
  echo "  1) tui             单机 TUI（自动装 daemon）"
  echo "  2) server          控制面板（叠加 daemon）"
  echo "  3) agent           远程节点（daemon 反向 dial panel WebSocket）"
  echo "  4) update          拉 latest 二进制原子升级（保留现有角色）"
  echo "  5) update-script   更新本地升级脚本（不动二进制）"
  echo "  6) uninstall       卸载（再问要卸哪个角色）"
  echo "  7) reset-password  重置面板 admin 密码"
  read -rp "输入数字或名称: " choice
  case "$choice" in
    1|tui)       mode=tui ;;
    2|server)    mode=server ;;
    3|agent)     mode=agent ;;
    4|update)    mode=update ;;
    5|update-script) mode=update-script ;;
    6|uninstall) mode=uninstall ;;
    7|reset-password) mode=reset-password ;;
    *) die "未知选项: $choice" ;;
  esac
fi

if [[ "$mode" != "uninstall" && "$purge" -eq 1 ]]; then
  die "--purge 仅 uninstall 模式有效"
fi

# Per-mode parameter prompts.
case "$mode" in
  agent)
    panel_url="${panel_url:-${PANEL_URL:-}}"
    token="${token:-${AGENT_TOKEN:-}}"
    if [[ -z "$panel_url" && -t 0 ]]; then
      read -rp "Panel URL（如 https://panel.example.com）: " panel_url
    fi
    if [[ -z "$token" && -t 0 ]]; then
      read -rp "Agent bearer token（从面板节点详情页拷贝）: " token
    fi
    [[ -n "$panel_url" ]] || die "agent 模式需要 --panel-url 或 PANEL_URL"
    [[ -n "$token" ]] || die "agent 模式需要 --token 或 AGENT_TOKEN"
    ;;
  server)
    if [[ -z "$addr" && -z "${PANEL_ADDR:-}" ]]; then
      # Preserve existing bind address on re-install.
      if [[ -f "$SYSTEMD_DIR/nft-server.service" ]]; then
        addr="$(sed -n 's/^ExecStart=.*nft-server --addr //p' "$SYSTEMD_DIR/nft-server.service" | head -1)"
      fi
      if [[ -z "$addr" && -t 0 ]]; then
        read -rp "面板绑定地址（端口或 地址:端口，默认 :7788）: " _port
        _port="${_port:-7788}"
        if [[ "$_port" == *:* ]]; then
          addr="$_port"
        else
          addr=":$_port"
        fi
      else
        addr="${addr:-:7788}"
      fi
    else
      addr="${addr:-${PANEL_ADDR:-:7788}}"
    fi
    ;;
  uninstall)
    if [[ -z "${UNINSTALL_TARGET:-}" && -t 0 ]]; then
      read -rp "卸载哪个角色 [server/agent/daemon/all]: " UNINSTALL_TARGET
    fi
    UNINSTALL_TARGET="${UNINSTALL_TARGET:-}"
    [[ -n "$UNINSTALL_TARGET" ]] || die "uninstall 需要指定角色"
    ;;
esac

# Uninstall takes a separate code path (no download needed).
if [[ "$mode" == "uninstall" ]]; then
  do_uninstall "$UNINSTALL_TARGET" "$purge"
  exit 0
fi

# Reset-password is local-only: no download, just rewrite the admin password in
# the existing panel DB via the installed binary, bouncing the server unit.
if [[ "$mode" == "reset-password" ]]; then
  do_reset_password
  exit 0
fi

# update-script: refresh the local upgrade script only, no binary change.
if [[ "$mode" == "update-script" ]]; then
  do_update_script
  exit 0
fi

# Update is its own code path: no role unit changes, only binary swap.
if [[ "$mode" == "update" ]]; then
  ensure_runtime_deps
  do_update
  exit 0
fi

# All install modes need binaries + the daemon unit. Resolve the release base,
# download/verify the role's binaries, then layer the role-specific unit on top.
ensure_runtime_deps
remove_legacy_units

release_tag="$(resolve_release_tag)"
base="$(release_download_base "$release_tag")"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# Every role installs nft-agent (the node daemon + TUI); only server adds the
# panel binary on top. Agent mode prefers the panel's /v1/binary so the node
# never talks to GitHub.
note "[1/4] 下载 nft-agent ($RELEASE / linux-$HOST_GOARCH) ..."
if [[ "$mode" == "agent" && -n "${panel_url:-}" ]]; then
  agent_sha="$(download_agent_from_panel "$tmp/nft-agent" "$panel_url")"
else
  agent_sha="$(download_role_binary "$base" nft-agent "$tmp/nft-agent")"
fi
if [[ "$mode" == "server" ]]; then
  note "      下载 nft-server ($RELEASE / linux-$HOST_GOARCH) ..."
  download_role_binary "$base" nft-server "$tmp/nft-server" >/dev/null
fi

note "[2/4] 安装到 $INSTALL_DIR ..."
# Some minimal images omit /usr/local/sbin; create before install(1).
mkdir -p "$INSTALL_DIR"
install -m 0755 "$tmp/nft-agent" "$INSTALL_DIR/nft-agent"
if [[ "$mode" == "server" ]]; then
  install -m 0755 "$tmp/nft-server" "$INSTALL_DIR/nft-server"
fi

note "[3/4] 写入身份文件 + 持久化升级脚本/代理 ..."
write_agent_identity "$release_tag" "$agent_sha"
persist_gh_proxy
persist_script
note "[4/4] 清除临时脚本和下载缓存 ..."
if [[ -n "${tmp:-}" && -d "$tmp" ]]; then
  rm -rf "$tmp"
  note "已清除临时目录: $tmp"
fi
tmp=""
trap - EXIT
note "已清除临时二进制缓存"

primary_ip=$(hostname -I 2>/dev/null | awk '{print $1}' || true)
primary_ip="${primary_ip:-<本机IP>}"

case "$mode" in
  tui)
    switch_role_cleanup tui
    write_daemon_unit ""
    systemctl daemon-reload
    systemctl enable --now nft-daemon.service
    cat <<EOF

$(ok "===== TUI 安装完成 =====")
host daemon 已作为 systemd 服务启动：nft-daemon.service
运行 TUI:   $INSTALL_DIR/nft-agent
TUI 会自动连接到上面的 daemon；规则在 daemon 重启后自动恢复。

文档:  https://github.com/$REPO#readme
EOF
    ;;

  server)
    switch_role_cleanup server
    write_daemon_unit ""
    write_server_unit "$addr"
    systemctl daemon-reload
    systemctl enable --now nft-daemon.service
    systemctl enable --now nft-server.service
    sleep 2
    _admin_pw="$(journalctl -u nft-server.service --since '30 seconds ago' --no-pager -o cat 2>/dev/null \
                 | sed -n 's/.*密  码: *//p' | head -1)"
    echo ""
    ok "===== Server 安装完成 ====="
    if [[ "$addr" == :* ]]; then
      echo "面板:        http://$primary_ip$addr"
    else
      echo "面板:        http://$addr"
    fi
    echo "daemon unit: nft-daemon.service (nft-agent daemon)"
    echo "server unit: nft-server.service (nft-server)"
    if [[ -n "$_admin_pw" ]]; then
      echo ""
      echo "管理员账号:  admin"
      echo "管理员密码:  $_admin_pw"
      echo ""
      echo "请妥善保存密码！可通过面板修改或 install.sh reset-password 重置。"
    else
      echo ""
      echo "非首次安装，admin 密码沿用之前设置的密码。"
      echo "如需重置: nft-upgrade reset-password"
    fi
    ;;

  agent)
    switch_role_cleanup agent
    # Normalize URL: https→wss, http→ws; append /v1/agents if path empty.
    # The control channel carries root-level upgrade frames, so plaintext
    # (http/ws) is refused unless the operator explicitly opts in with
    # --insecure / NFTF_ALLOW_INSECURE=1 (local testing only).
    panel_url="${panel_url:-${PANEL_URL:-}}"
    [[ -n "$panel_url" ]] || die "agent 模式需要 --panel-url 或 PANEL_URL"
    insecure_scheme=""
    case "$panel_url" in
      https://*) panel_url="wss://${panel_url#https://}" ;;
      wss://*) ;;
      http://*)  panel_url="ws://${panel_url#http://}";  insecure_scheme=1 ;;
      ws://*) insecure_scheme=1 ;;
      *) die "panel-url 必须以 http(s):// 或 ws(s):// 开头" ;;
    esac
    connect_insecure_arg=""
    if [[ -n "$insecure_scheme" ]]; then
      if [[ -n "$allow_insecure" ]]; then
        warn "使用明文控制信道 $panel_url —— 存在中间人注入升级帧实现 root RCE 的风险，仅限本地测试"
        connect_insecure_arg=" --insecure-connect"
      else
        die "拒绝明文控制信道：--panel-url 请使用 https:// (wss://)。控制信道会下发 root 级升级帧，明文可被中间人劫持实现 RCE；确为本地测试请加 --insecure（或 NFTF_ALLOW_INSECURE=1）"
      fi
    fi
    case "$panel_url" in
      *"/v1/agents"|*"/v1/agents/") ;;
      */) panel_url="${panel_url}v1/agents" ;;
      *)  panel_url="${panel_url}/v1/agents" ;;
    esac
    mkdir -p /etc/nft
    # Do NOT use `install … /dev/stdin` — on some VPS images install(1) cannot
    # open /dev/stdin and aborts with "No such file or directory" after the
    # binary is already laid down, leaving the agent never started.
    umask 077
    printf '%s' "$token" > /etc/nft/panel.token
    chmod 600 /etc/nft/panel.token
    range_arg=""
    [[ -n "$port_range" ]] && range_arg=" --port-range $port_range"
    relay_arg=""
    [[ -n "$relay_host" ]] && relay_arg+=" --relay-host $relay_host"
    [[ -n "$relay_host_v6" ]] && relay_arg+=" --relay-host-v6 $relay_host_v6"
    write_daemon_unit " --connect $panel_url --panel-token-file /etc/nft/panel.token${range_arg}${relay_arg}${connect_insecure_arg}"
    systemctl daemon-reload
    # enable --now 对已运行的 daemon 是 no-op，不会重启；装 agent 时 daemon 往往
    # 已在运行（纯 daemon 段或先前角色），必须 restart 才能让新写入的 --connect
    # 参数真正生效，否则旧进程继续以无 --connect 的纯 daemon 模式运行、永不上线。
    # reset-failed：启动次数超限后 unit 停在 failed，不清理则这次 restart 不会起来。
    systemctl enable nft-daemon.service
    systemctl reset-failed nft-daemon.service || true
    systemctl restart nft-daemon.service
    cat <<EOF

$(ok "===== Agent 安装完成 =====")
daemon 已通过 WebSocket 连向 $panel_url
本机不再暴露任何 HTTP 端口给 panel；如要排查，查看
  journalctl -u nft-daemon.service -f

文档:  https://github.com/$REPO#readme
EOF
    ;;

  *) die "内部错误: 未处理的模式 $mode" ;;
esac

cleanup_bootstrap_script
