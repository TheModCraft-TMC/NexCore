# Stage 1: Node runtime and CLI preparation
FROM node:24.22.3-bookworm-slim AS builder

# Normalize source files used by both runtime targets.
RUN apt-get update \
    && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends dos2unix \
    && rm -rf /var/lib/apt/lists/*

# Keep npm consistent in the master, runner, and preset manifests.
RUN npm install -g --ignore-scripts npm@12.2.3

# Copy CLI source
COPY cli/ /app/cli/
# Fix line endings and make executable
RUN find /app/cli -type f -exec dos2unix {} + && chmod +x /app/cli/index.js

# Lightweight public webhook/event master. Build with: --target master
FROM builder AS master
WORKDIR /app
LABEL org.opencontainers.image.title="NexCore Master" \
      org.opencontainers.image.version="0.9.0" \
      org.opencontainers.image.source="https://github.com/GruenerNinja/NexCore"
EXPOSE 8080
CMD ["node", "/app/cli/index.js", "master"]

# Local deployment runner.
# CVE-2026-123007: await a verified upstream fix; 1.31.8.1 is also affected.
# Track https://github.com/openresty/openresty/issues/1166 before changing this pin.
FROM openresty/openresty:1.31.1.1-2-bookworm-fat AS runner

# Set environment variables for pnpm
ENV PNPM_HOME="/pnpm"
ENV PATH="$PNPM_HOME:$PATH"

LABEL authors="TheModCraft" \
      org.opencontainers.image.title="NexCore Runner" \
      org.opencontainers.image.version="0.9.0" \
      org.opencontainers.image.source="https://github.com/GruenerNinja/NexCore"

# Reuse the pinned Node LTS runtime instead of installing it through a remote
# setup script.
COPY --from=builder /usr/local/bin/ /usr/local/bin/
COPY --from=builder /usr/local/lib/node_modules/ /usr/local/lib/node_modules/

# Install build tools and current package managers.
RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
    git \
    bash \
    python3 \
    make \
    g++ \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

RUN rm -f /usr/local/bin/yarn /usr/local/bin/yarnpkg /usr/local/bin/pnpm /usr/local/bin/pnpx \
    && npm install -g --ignore-scripts corepack@0.36.0 serve@14.2.8 \
    && corepack enable \
    && corepack prepare pnpm@11.28.13 --activate \
    && corepack prepare yarn@1.22.22 --activate \
    && node --version \
    && npm --version \
    && pnpm --version \
    && yarn --version \
    && serve --version

WORKDIR /app

# Copy CLI from builder stage
COPY --from=builder /app/cli/ /app/cli/
# Create symlink for CLI
RUN ln -s /app/cli/index.js /usr/local/bin/nextcli

# Copy presets
COPY ./presets /app/presets

EXPOSE 80

CMD ["nextcli", "watch"]
