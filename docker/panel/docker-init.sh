#!/bin/bash
# kids-docker-init
# Fix volume ownership, then run the panel as the unprivileged kids user.
# The long-running process is the program exec'd by panel-start.sh, not this file.
# This file is the Docker entrypoint. Keep it root-owned and outside the kids tree.
#
# 1Panel recreate keeps /var/lib/nft. An older nft-server.next on that volume
# would hide the image that was just pulled. When the image binary changes,
# drop that file and point the starter at the image program. A restart of the
# same image leaves a newer next file alone so an in-place switch still works.
set -eu

mkdir -p /var/lib/nft /usr/local/lib/kids
if id kids >/dev/null 2>&1; then
  chown -R kids:kids /var/lib/nft /usr/local/lib/kids
fi
if [ -f /var/lib/nft/bootstrap-admin-password ]; then
  chmod 600 /var/lib/nft/bootstrap-admin-password 2>/dev/null || true
  if id kids >/dev/null 2>&1; then
    chown kids:kids /var/lib/nft/bootstrap-admin-password 2>/dev/null || true
  fi
fi

image_bin=/usr/local/lib/kids/nft-server
stamp=/var/lib/nft/image-stamp
if [ -x "$image_bin" ]; then
  if command -v sha256sum >/dev/null 2>&1; then
    image_id="$(sha256sum "$image_bin" | awk '{print $1}')"
  else
    image_id="$(stat -c '%s-%Y' "$image_bin" 2>/dev/null || wc -c <"$image_bin")"
  fi
  old_id="$(tr -d '\r\n' <"$stamp" 2>/dev/null || true)"
  if [ "$image_id" != "$old_id" ]; then
    rm -f /var/lib/nft/nft-server.next
    printf '%s\n' "$image_bin" > /var/lib/nft/nft-server.live
    printf '%s\n' "$image_id" > "$stamp"
    if id kids >/dev/null 2>&1; then
      chown kids:kids /var/lib/nft/nft-server.live "$stamp" 2>/dev/null || true
    fi
  fi
fi
if [ ! -s /var/lib/nft/nft-server.live ]; then
  printf '%s\n' /usr/local/lib/kids/nft-server > /var/lib/nft/nft-server.live
  chown kids:kids /var/lib/nft/nft-server.live 2>/dev/null || true
fi

addr="${NFT_ADDR:-:7788}"
db="${NFT_DB:-/var/lib/nft/panel.db}"
if id kids >/dev/null 2>&1 && command -v setpriv >/dev/null 2>&1; then
  exec setpriv --reuid=kids --regid=kids --init-groups \
    /usr/local/lib/kids/panel-start.sh --addr "$addr" --db "$db" "$@"
fi
exec /usr/local/lib/kids/panel-start.sh --addr "$addr" --db "$db" "$@"
