FROM node:20-slim AS runner

ENV PNPM_HOME="/pnpm"
ENV PATH="$PNPM_HOME:$PATH"

RUN corepack enable
LABEL authors="TheModCraft"

# Install dependencies
RUN apt-get update && apt-get install -y \
    nginx git bash dos2unix python3 make g++ curl ca-certificates && \
    rm -rf /var/lib/apt/lists/*

WORKDIR /app

# Copy CLI and fix line endings
COPY cli/ /app/cli/
RUN find /app/cli -type f -exec dos2unix {} + && chmod +x /app/cli/index.js
RUN ln -s /app/cli/index.js /usr/local/bin/nextcli

COPY ./presets /app/presets

# NGINX config is generated at runtime by the CLI based on detected framework

EXPOSE 80

CMD ["nextcli", "watch"]