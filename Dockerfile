# Latest verified Current release. Override NODE_IMAGE to use patched Node 24 LTS.
ARG NODE_IMAGE=node:26.12.1-bookworm-slim@sha256:28147155d47dc31abe0a46e0d12b59b2fb3d0a2dcc5dc65fce76a074180b16fe
# TODO: digest-pin these two like the images above once versions are chosen.
ARG GO_IMAGE=golang:1.27-bookworm
ARG BUN_IMAGE=oven/bun:1.3.4-debian
ARG OPENRESTY_IMAGE=openresty/openresty:1.31.1.1-5-bookworm-fat@sha256:95acfebf0811609688858004183e2ead7133f883855f6c07b2d064cbbdde26f2

FROM ${NODE_IMAGE} AS node-runtime
RUN apt-get update \
    && apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/*

# Normalize CLI sources without adding dos2unix to either final image.
FROM node-runtime AS builder
RUN apt-get update \
    && apt-get install -y --no-install-recommends dos2unix \
    && rm -rf /var/lib/apt/lists/*
COPY cli/ /app/cli/
RUN find /app/cli -type f -exec dos2unix {} + \
    && chmod +x /app/cli/index.js

# ─── Master: Go control plane + Bun build workers ────────────────────────────
# docker build --target master ...  The only image that holds the GitHub token
# and the release signing key. It builds, signs, and serves runtime packages.
# One static Go binary for both roles: `nexcore master` and `nexcore replica`.
# Runs on the build machine's own architecture and cross-compiles, so
# multi-arch builds do not run Go (or its tests) under emulation.
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS core-build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src/core
COPY core/go.mod ./
COPY core/*.go ./
COPY cli/nginx/ /src/cli/nginx/
COPY presets/ /src/presets/
RUN go test ./... \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
       go build -trimpath -ldflags="-s -w" -o /out/nexcore .

FROM ${BUN_IMAGE} AS bun

FROM node-runtime AS master
# Bun replaces npm/yarn/pnpm here. Node stays because framework CLIs run on it
# and replicas run the output on the same Node major (checked per release).
RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates python3 make g++ \
    && rm -rf /var/lib/apt/lists/* \
    && rm -f /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack /usr/local/bin/yarn /usr/local/bin/yarnpkg \
    && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack /opt/yarn-* \
    && useradd --system --create-home --home-dir /home/nexcore --shell /usr/sbin/nologin nexcore \
    && mkdir -p /var/lib/nexcore \
    && chown nexcore:nexcore /var/lib/nexcore
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
RUN ln -s /usr/local/bin/bun /usr/local/bin/bunx \
    && bun --version && node --version && git --version
COPY --from=core-build /out/nexcore /usr/local/bin/nexcore
LABEL org.opencontainers.image.title="NexCore Master" \
      org.opencontainers.image.version="0.10.0" \
      org.opencontainers.image.source="https://github.com/GruenerNinja/NexCore"
USER nexcore
ENV DATA_DIR=/var/lib/nexcore
VOLUME /var/lib/nexcore
EXPOSE 8080
ENTRYPOINT ["nexcore"]
CMD ["master"]

# ─── Legacy Node master (webhook relay only) ─────────────────────────────────
FROM node-runtime AS master-legacy
RUN rm -f /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack /usr/local/bin/yarn /usr/local/bin/yarnpkg \
    && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack /opt/yarn-*
WORKDIR /app
COPY --from=builder /app/cli/ /app/cli/
EXPOSE 8080
CMD ["node", "/app/cli/index.js", "master"]

# ─── Replica: serves signed packages, never builds ───────────────────────────
# docker build --target replica ...  OpenResty + Node (for SSR apps) + the Go
# binary. No git, npm, package manager, compiler, or Node CLI; it holds no
# GitHub token and no signing key. Static sites are served without Node.
FROM ${OPENRESTY_IMAGE} AS replica
RUN apt-get update \
    && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends ca-certificates libatomic1 \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /var/lib/nexcore-replica
COPY --from=node-runtime /usr/local/bin/node /usr/local/bin/node
COPY --from=core-build /out/nexcore /usr/local/bin/nexcore
COPY cli/nginx/base.conf cli/nginx/ssr_cache.lua /app/nginx/
COPY presets/ /app/presets/
RUN find /app/presets -type f ! -name nginx.conf -delete \
    && node --version && openresty -v
LABEL org.opencontainers.image.title="NexCore Replica" \
      org.opencontainers.image.version="0.10.0" \
      org.opencontainers.image.source="https://github.com/GruenerNinja/NexCore"
VOLUME /var/lib/nexcore-replica
EXPOSE 80
ENTRYPOINT ["nexcore"]
CMD ["replica"]

# Local deployment runner. Keep Bookworm in both bases for binary compatibility.
FROM ${OPENRESTY_IMAGE} AS runner
ENV PNPM_HOME="/pnpm" \
    COREPACK_HOME="/opt/corepack"
ENV PATH="${PNPM_HOME}:${PATH}"

LABEL authors="TheModCraft" \
      org.opencontainers.image.title="NexCore Runner" \
      org.opencontainers.image.version="0.9.1" \
      org.opencontainers.image.source="https://github.com/GruenerNinja/NexCore"

COPY --from=node-runtime /usr/local/bin/node /usr/local/bin/node
COPY --from=node-runtime /usr/local/lib/node_modules/npm/ /usr/local/lib/node_modules/npm/
RUN ln -s /usr/local/lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
    && ln -s /usr/local/lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx

RUN apt-get update \
    && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends \
        git bash python3 make g++ ca-certificates libatomic1 \
    && rm -rf /var/lib/apt/lists/*

RUN npm install --global --ignore-scripts npm@12.2.1 corepack@0.36.0 \
    && corepack enable \
    && corepack install --global pnpm@12.15.0 yarn@1.22.22 \
    && npm cache clean --force

# Install serve from a lockfile so its vulnerable compression dependency can
# be overridden. A global `npm install serve` ignores this project's overrides.
COPY runtime-tools/package.json runtime-tools/package-lock.json /opt/nexcore-tooling/
RUN npm ci --prefix /opt/nexcore-tooling --omit=dev --ignore-scripts \
    && ln -s /opt/nexcore-tooling/node_modules/serve/build/main.js /usr/local/bin/serve \
    && node -e 'const p = require("/opt/nexcore-tooling/node_modules/compression/package.json"); if (p.version !== "1.8.2") throw new Error("Unexpected compression version: " + p.version)' \
    && rm -rf /usr/local/lib/node_modules/npm/node_modules/ip-address /usr/local/lib/node_modules/npm/node_modules/undici \
    && ln -s /opt/nexcore-tooling/node_modules/ip-address /usr/local/lib/node_modules/npm/node_modules/ip-address \
    && ln -s /opt/nexcore-tooling/node_modules/undici /usr/local/lib/node_modules/npm/node_modules/undici \
    && npm cache clean --force

WORKDIR /app
COPY --from=builder /app/cli/ /app/cli/
RUN ln -s /app/cli/index.js /usr/local/bin/nextcli
COPY presets/ /app/presets/

RUN node --version \
    && npm --version \
    && pnpm --version \
    && yarn --version \
    && serve --version \
    && openresty -v

EXPOSE 80
CMD ["nextcli", "watch"]
