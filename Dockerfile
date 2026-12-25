# Node 24 LTS with the November 2026 security fixes (from v0.9.2).
# Master and replica must share this Node major: release packages record the
# module ABI and replicas reject mismatches.
ARG NODE_IMAGE=node:24.22.3-bookworm-slim@sha256:873f586f3794f52281bd039bf02c048a0be08fde619338f9941bad1eb6b34530
ARG GO_IMAGE=golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e
ARG BUN_IMAGE=oven/bun:1.5.0-debian@sha256:5093ee12bc622d7a9bff71ead39a6f248e68d4161646ed6a208daa9464464709
ARG RUST_IMAGE=rust:1.100.1-slim-bookworm@sha256:47145dcd375f5f2a29b245a79009b5a341c6001cf42e9bff5f5e5ab9f4abf16a
ARG DEBIAN_IMAGE=debian:bookworm-20261218-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c
# Static base with CA certificates and a non-root user; no shell, no package manager.
ARG MASTER_BASE=gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
# OpenResty 1.31.9.1 includes the NGINX 1.31.9 security fixes.
# https://openresty.org/en/ann-1031009001.html
ARG OPENRESTY_IMAGE=openresty/openresty:1.31.9.1-1-bookworm-fat@sha256:2ccd2e2c98c6f8d28f9168433410119bdb8ce04e34ba52c26836a435fde94e4e

FROM ${NODE_IMAGE} AS node-runtime
RUN apt-get update \
    && apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/*

# Normalize CLI sources without adding dos2unix to either final image.
FROM node-runtime AS cli-build
RUN apt-get update \
    && apt-get install -y --no-install-recommends dos2unix \
    && rm -rf /var/lib/apt/lists/*
COPY cli/ /app/cli/
RUN find /app/cli -type f -exec dos2unix {} + \
    && chmod +x /app/cli/index.js

# ─── Go binary: `nexcore master | builder | replica` ─────────────────────────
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
RUN go test -short ./... \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
       go build -trimpath -ldflags="-s -w" -o /out/nexcore . \
    && mkdir -p /out/master-data /out/builder-data

# ─── Master: webhooks, job queue, package registry, signing ──────────────────
# docker build --target master ...  Holds GITHUB_TOKEN and the signing key,
# fetches sources from GitHub's API, and never runs build code: no git, no
# toolchains, no shell.
FROM ${MASTER_BASE} AS master
COPY --from=core-build /out/nexcore /usr/local/bin/nexcore
COPY --from=core-build --chown=65532:65532 /out/master-data /var/lib/nexcore
LABEL org.opencontainers.image.title="NexCore Master" \
      org.opencontainers.image.version="0.10.0" \
      org.opencontainers.image.source="https://github.com/GruenerNinja/NexCore"
ENV DATA_DIR=/var/lib/nexcore
VOLUME /var/lib/nexcore
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/nexcore"]
CMD ["master"]

# ─── Scaler: starts one-job builders on demand ───────────────────────────────
# docker build --target scaler ...  Reads GET /builders/demand from the master
# and starts builder containers through this host's Docker socket. Runs as root
# to use the socket; holds BUILDER_TOKEN, no other secret, and serves nothing.
FROM ${MASTER_BASE} AS scaler
COPY --from=core-build /out/nexcore /usr/local/bin/nexcore
LABEL org.opencontainers.image.title="NexCore Scaler" \
      org.opencontainers.image.version="0.10.0" \
      org.opencontainers.image.source="https://github.com/GruenerNinja/NexCore"
USER 0:0
ENTRYPOINT ["/usr/local/bin/nexcore"]
CMD ["scaler"]

# ─── Builders: claim jobs from the master, hold no secrets ───────────────────
# /var/lib/nexcore-cache is owned by the builder user so a named volume mounted
# there (shared by all builders, e.g. via the scaler) starts out writable.
# Each runs as an unprivileged user and only needs MASTER_URL and BUILDER_TOKEN.

# Node frameworks with Bun. Shares NODE_IMAGE with the replica so the recorded
# Node module ABI matches.
FROM ${BUN_IMAGE} AS bun
FROM node-runtime AS builder-node
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates python3 make g++ \
    && rm -rf /var/lib/apt/lists/* \
    && rm -f /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack /usr/local/bin/yarn /usr/local/bin/yarnpkg \
    && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack /opt/yarn-* \
    && useradd --system --uid 10001 --create-home --shell /usr/sbin/nologin nexcore \
    && install -d -o nexcore -g nexcore /var/lib/nexcore-builder /var/lib/nexcore-cache
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
RUN ln -s /usr/local/bin/bun /usr/local/bin/bunx && bun --version && node --version
COPY --from=core-build /out/nexcore /usr/local/bin/nexcore
LABEL org.opencontainers.image.title="NexCore Builder (Node/Bun)" org.opencontainers.image.version="0.10.0"
USER nexcore
ENV BUILDER_KINDS=node DATA_DIR=/var/lib/nexcore-builder
VOLUME /var/lib/nexcore-builder
ENTRYPOINT ["nexcore"]
CMD ["builder"]

# Spring Boot: the JDK is downloaded per job (verified), Maven/Gradle via wrappers.
FROM ${DEBIAN_IMAGE} AS builder-java
RUN apt-get update \
    && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends ca-certificates curl unzip \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --create-home --shell /usr/sbin/nologin nexcore \
    && install -d -o nexcore -g nexcore /var/lib/nexcore-builder /var/lib/nexcore-cache
COPY --from=core-build /out/nexcore /usr/local/bin/nexcore
LABEL org.opencontainers.image.title="NexCore Builder (Java)" org.opencontainers.image.version="0.10.0"
USER nexcore
ENV BUILDER_KINDS=java DATA_DIR=/var/lib/nexcore-builder
VOLUME /var/lib/nexcore-builder
ENTRYPOINT ["nexcore"]
CMD ["builder"]

# Go services: cross-compiles static binaries for every replica platform.
# GOTOOLCHAIN=auto fetches newer toolchains a go.mod asks for (checksum-verified).
FROM ${GO_IMAGE} AS builder-go
RUN useradd --system --uid 10001 --create-home --shell /usr/sbin/nologin nexcore \
    && install -d -o nexcore -g nexcore /var/lib/nexcore-builder /var/lib/nexcore-cache
COPY --from=core-build /out/nexcore /usr/local/bin/nexcore
LABEL org.opencontainers.image.title="NexCore Builder (Go)" org.opencontainers.image.version="0.10.0"
USER nexcore
ENV BUILDER_KINDS=go DATA_DIR=/var/lib/nexcore-builder
VOLUME /var/lib/nexcore-builder
ENTRYPOINT ["nexcore"]
CMD ["builder"]

# Rust services: builds natively, so run one per replica architecture.
# The builder user owns RUSTUP_HOME so rust-toolchain.toml can add toolchains.
FROM ${RUST_IMAGE} AS builder-rust
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates pkg-config libssl-dev \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --create-home --shell /usr/sbin/nologin nexcore \
    && install -d -o nexcore -g nexcore /var/lib/nexcore-builder /var/lib/nexcore-cache \
    && chown -R nexcore:nexcore "$RUSTUP_HOME"
COPY --from=core-build /out/nexcore /usr/local/bin/nexcore
LABEL org.opencontainers.image.title="NexCore Builder (Rust)" org.opencontainers.image.version="0.10.0"
USER nexcore
ENV BUILDER_KINDS=rust DATA_DIR=/var/lib/nexcore-builder
VOLUME /var/lib/nexcore-builder
ENTRYPOINT ["nexcore"]
CMD ["builder"]

# ─── Legacy Node master (webhook relay only) ─────────────────────────────────
FROM node-runtime AS master-legacy
RUN rm -f /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack /usr/local/bin/yarn /usr/local/bin/yarnpkg \
    && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack /opt/yarn-*
WORKDIR /app
COPY --from=cli-build /app/cli/ /app/cli/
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
      org.opencontainers.image.version="0.10.0" \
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

RUN npm install --global --ignore-scripts npm@12.2.3 corepack@0.36.0 \
    && corepack enable \
    && corepack install --global pnpm@12.15.0 yarn@1.22.22 \
    && npm cache clean --force

# Install serve from a lockfile (serve 14.2.8 with compression 1.8.2). npm
# 12.2.3 already bundles patched undici 6.29.1 and ip-address 10.7.5, so the
# earlier replacement of npm's bundled copies is no longer needed.
COPY runtime-tools/package.json runtime-tools/package-lock.json /opt/nexcore-tooling/
RUN npm ci --prefix /opt/nexcore-tooling --omit=dev --ignore-scripts \
    && ln -s /opt/nexcore-tooling/node_modules/serve/build/main.js /usr/local/bin/serve \
    && node -e 'const p = require("/opt/nexcore-tooling/node_modules/compression/package.json"); if (p.version !== "1.8.2") throw new Error("Unexpected compression version: " + p.version)' \
    && npm cache clean --force

WORKDIR /app
COPY --from=cli-build /app/cli/ /app/cli/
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
