# Stage 1: Builder (for CLI preparation)
FROM node:20-slim AS builder

# Install corepack for pnpm (if needed for CLI build, though not currently used)
RUN corepack enable

# Copy CLI source
COPY cli/ /app/cli/
# Fix line endings and make executable
RUN find /app/cli -type f -exec dos2unix {} + && chmod +x /app/cli/index.js

# Stage 2: Runner (OpenResty base)
FROM openresty/openresty:latest AS runner

# Set environment variables for pnpm (will be installed later)
ENV PNPM_HOME="/pnpm"
ENV PATH="$PNPM_HOME:$PATH"

LABEL authors="TheModCraft"

# Install necessary tools and Node.js/pnpm on the OpenResty base image
# OpenResty base is typically Debian, so apt-get is used.
RUN apt-get update && apt-get install -y \
    curl \
    git \
    bash \
    dos2unix \
    python3 \
    make \
    g++ \
    ca-certificates \
    # Install Node.js v20
    && curl -fsSL https://deb.nodesource.com/setup_20.x | bash - \
    && apt-get install -y nodejs \
    # Clean up apt cache
    && rm -rf /var/lib/apt/lists/*

# Install pnpm globally
RUN npm install -g pnpm

WORKDIR /app

# Copy CLI from builder stage
COPY --from=builder /app/cli/ /app/cli/
# Create symlink for CLI
RUN ln -s /app/cli/index.js /usr/local/bin/nextcli

# Copy presets
COPY ./presets /app/presets

EXPOSE 80

# OpenResty's Nginx is usually configured to run in the foreground by default.
# Our CLI will manage its startup.
CMD ["nextcli", "watch"]
