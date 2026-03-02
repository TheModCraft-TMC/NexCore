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
COPY cli.js /usr/local/bin/nextcli
RUN dos2unix /usr/local/bin/nextcli && chmod +x /usr/local/bin/nextcli

COPY ./presets /app/presets

# Copy NGINX configuration
COPY nginx.conf /etc/nginx/sites-available/default
RUN ln -sf /etc/nginx/sites-available/default /etc/nginx/sites-enabled/default

EXPOSE 80

CMD ["nextcli", "watch"]