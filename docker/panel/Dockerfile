# Official kids panel image. nft-agent stays on the node host.
# The entrypoint is not the running program, so later upgrades replace a
# side file and restart through the starter.
#
#   docker compose -f docker/panel/compose.yml up -d --build
#
# On a machine that only has Docker, use scripts/install-docker-panel.sh.
# That script downloads the release and does not need the Go toolchain.

FROM node:22-bookworm-slim AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build \
 && grep -q '<title>nft</title>' dist/index.html

FROM golang:1.26.3-bookworm AS build
WORKDIR /src
ARG VERSION=dev
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
# Pack both agents into nft-server so a node can install from the panel.
RUN set -eu; \
    LDFLAGS="-s -w -X nft/internal/server.buildVersion=${VERSION}"; \
    for arch in amd64 arm64; do \
      CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -buildvcs=false -ldflags "$LDFLAGS" \
        -o /tmp/nft-agent-linux-$arch ./cmd/nft-agent; \
    done; \
    cp /tmp/nft-agent-linux-amd64 internal/agentbin/linux-amd64; \
    cp /tmp/nft-agent-linux-arm64 internal/agentbin/linux-arm64; \
    test "$(stat -c%s internal/agentbin/linux-amd64)" -gt 1048576; \
    test "$(stat -c%s internal/agentbin/linux-arm64)" -gt 1048576; \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "$LDFLAGS" \
      -o /out/nft-server ./cmd/nft-server

FROM debian:bookworm-slim
ARG VERSION=dev
LABEL org.opencontainers.image.title="kids" \
      org.opencontainers.image.description="kids panel" \
      org.opencontainers.image.version="${VERSION}"
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      bash ca-certificates curl tzdata passwd util-linux \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --uid 65532 --home-dir /var/lib/nft --no-create-home kids \
 && mkdir -p /usr/local/lib/kids /var/lib/nft \
 && chown -R kids:kids /usr/local/lib/kids /var/lib/nft

COPY --from=build /out/nft-server /usr/local/lib/kids/nft-server
COPY internal/server/panel-start.sh /usr/local/lib/kids/panel-start.sh
COPY internal/server/container-upgrade.sh /usr/local/sbin/nft-upgrade
COPY docker/panel/docker-init.sh /usr/local/sbin/kids-docker-init
RUN sed -i 's/\r$//' \
      /usr/local/lib/kids/panel-start.sh \
      /usr/local/sbin/nft-upgrade \
      /usr/local/sbin/kids-docker-init \
 && cp /usr/local/lib/kids/panel-start.sh /usr/local/sbin/nft-server \
 && chmod 755 \
      /usr/local/lib/kids/nft-server \
      /usr/local/lib/kids/panel-start.sh \
      /usr/local/sbin/nft-server \
      /usr/local/sbin/nft-upgrade \
      /usr/local/sbin/kids-docker-init \
 && chown root:root /usr/local/sbin/kids-docker-init \
 && printf '%s\n' /usr/local/lib/kids/nft-server > /var/lib/nft/nft-server.live \
 && chown kids:kids \
      /usr/local/lib/kids/nft-server \
      /usr/local/lib/kids/panel-start.sh \
      /usr/local/sbin/nft-server \
      /usr/local/sbin/nft-upgrade \
      /var/lib/nft/nft-server.live \
 && chown -R kids:kids /usr/local/lib/kids /var/lib/nft

ENV TZ=Asia/Shanghai \
    NFT_ADDR=:7788 \
    NFT_DB=/var/lib/nft/panel.db

EXPOSE 7788
VOLUME ["/var/lib/nft"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=5 \
  CMD curl -fsS http://127.0.0.1:7788/healthz || exit 1
ENTRYPOINT ["/usr/local/sbin/kids-docker-init"]
