# NexCore

NexCore builds a GitHub-hosted web application inside a local OpenResty container. A single public master receives GitHub webhooks and sends deploy events to every matching local instance over a persistent server-sent events (SSE) connection. Master-connected instances no longer poll GitHub, while legacy polling remains available during migration.

Tracked project files are left untouched by default. NexCore adapts to each framework's normal output paths; legacy preset patching is available only through an explicit opt-in.

## Architecture

```text
GitHub ── signed POST /webhooks/github ──▶ NexCore master
                                                   │
                                 authenticated SSE │
                       ┌───────────────────────────┼──────────────────────┐
                       ▼                           ▼                      ▼
                 local runner A              local runner B       local runner C
                 owner/site@main              owner/site@main       owner/api@main
```

The master routes each push by `repository.full_name` and branch. All connected instances subscribed to the same repository and branch are notified. Event IDs are retained in a bounded in-memory history so a reconnecting runner can receive pushes it missed during a short network interruption.

## Build once, serve everywhere (0.10)

The recommended setup builds each push exactly once, on the master, and ships a
signed runtime package to every replica. No Docker image is built per site and
replicas never clone, install, or build anything.

```text
GitHub ── signed webhook ──▶ master (Go)
                              ├─ build queue (BUILD_CONCURRENCY parallel builds)
                              ├─ git clone ─▶ bun install ─▶ bun run build ─▶ prune dev deps
                              ├─ pack runtime output, sign with Ed25519
                              └─ package registry (last RELEASE_RETENTION per target)
                                        │  release event (SSE) + download
                     ┌──────────────────┼──────────────────┐
                     ▼                  ▼                  ▼
                 replica A          replica B          replica C   (Go)
        verify signature + hash, unpack, start on the alternate port,
        reload OpenResty, stop the old release: zero-downtime swaps
```

Both roles are the same static Go binary (`core/`, standard library only):
`nexcore master` and `nexcore replica`. Node remains on replicas only to run
SSR application servers; static sites are served without it.

### How it works

**The master decides what is built.** Only repositories listed in
`BUILD_TARGETS` are cloned and built. A replica's `GITHUB_REPOSITORY` and
`GITHUB_BRANCH` are only a label that says which packages it wants. The
replica never contacts GitHub, needs no repository URL or token, and cannot
add repositories to the build list.

| | Master | Replica |
| --- | --- | --- |
| Which repositories exist | `BUILD_TARGETS=owner/site@main,…` | — |
| GitHub access | `GITHUB_TOKEN`, clones over HTTPS | none |
| `owner/site@main` | builds it and signs packages for it | subscribes to it and accepts only packages signed for it |

```text
GitHub push (owner/site@main) → master: listed in BUILD_TARGETS?
  yes → clone → build → sign "owner/site@main" → store
        → release event to replicas subscribed to owner/site@main
        → each replica fetches the newest package, verifies it, swaps it in
  no  → relayed to legacy runners only; nothing is built
```

**Notification is pushed, the package is pulled.** Each replica keeps one
outbound connection open to `GET /releases/events` (server-sent events). When a
build finishes, the master sends a short `release` event to the replicas of
that repository and branch. The event is only a hint: the replica then asks
`GET /releases/latest`, verifies the signed manifest, and downloads
`GET /releases/<id>/artifact` over plain HTTP. This split means:

- replicas accept no inbound connections, so they work behind NAT and the
  master needs no list of replica addresses;
- packages travel as binary downloads with a known size and hash, not as text
  over the event stream;
- a replica still installing a release finishes first and then fetches only the
  newest one, and a slow replica never holds up the others;
- on every connect and reconnect the replica checks `latest`, so one that was
  offline catches up immediately without any event replay.

**Why replicas cannot request builds.** Every replica holds `MASTER_TOKEN`. If
subscribing could add a repository to the build list, a compromised replica
could make the master clone and build any repository the GitHub token can
read, and building runs that repository's scripts on the most sensitive
machine. The explicit `BUILD_TARGETS` list closes that path.

**What a single builder gets you:**

- **One build per push, however many servers.** Ten replicas cost one build
  and ten downloads of a finished, often few-MB package.
- **Identical code everywhere.** Every replica runs the same bytes, checked by
  hash; independent builds on each server could resolve dependencies
  differently.
- **Secrets and tools in one place.** The token, git, compilers and
  `node_modules` exist only on the master.
- **Shared cache and parallel builds.** Bun's package cache is shared across
  sites, different sites build concurrently (`BUILD_CONCURRENCY`), and quick
  successive pushes to one site collapse into one build.
- **Fast scaling and recovery.** A new or restarted replica serves within
  seconds from a ready package instead of building first.

Security properties:

- `GITHUB_TOKEN` and `RELEASE_SIGNING_KEY` exist only on the master. Replicas
  refuse to start if either is set.
- NexCore secrets are removed from the environment at startup, so dependency
  install scripts, application builds, and SSR servers never see them. The git
  auth header goes through git's environment config, not its command line.
- Bun does not run dependency lifecycle scripts unless the project lists them in
  `trustedDependencies`.
- Replicas pin `RELEASE_PUBLIC_KEY`. A package is rejected unless its manifest
  signature is valid, its SHA-256 and size match, it targets this replica's
  repository/branch, platform and Node module ABI, and it is not older than the
  running release. A compromised network path or proxy cannot inject code.
- Packages contain the build output and the runtime code it needs, never the
  source tree, `.git`, build caches, or dev dependencies. Next.js `standalone`,
  Nuxt/SolidStart `.output`, and static sites ship without `node_modules`;
  Next.js without `standalone`, Remix, and Angular SSR ship production
  dependencies only.
- The replica image contains no git, npm, package manager, compiler, or Node
  CLI. SSR commands run the package's own binaries; nothing is downloaded at
  runtime. Packages are unpacked by Go code that rejects absolute paths, `..`,
  device files, and symlinks leaving the release directory.
- Each release gets its own directory and web root; a rejected or failing
  release never replaces the one being served.

Because the master builds and holds the signing key, it is the component to
protect most: keep its webhook port behind HTTPS and an allowlist of GitHub's
webhook IP ranges where possible, and rotate `RELEASE_SIGNING_KEY` (redeploying
replicas with the new public key) if the master is ever compromised.

Replicas must run on the same CPU architecture and Node major version as the
master, because native modules are built there. Mismatches are rejected.

Upgrading from 0.9 runners or the Node master? Follow the
[migration guide](docs/migration-0.10.md); sites can be moved one at a time.

### Spring Boot backends

The same master and replicas deploy Spring Boot applications (Maven or Gradle).
Add the repository to `BUILD_TARGETS` like any other; it is detected by the
Spring Boot plugin or parent in `pom.xml` / `build.gradle(.kts)`.

- **Build once, run on any CPU.** The master builds the boot jar once. A jar is
  platform independent, so the same signed package runs on amd64 and arm64
  replicas.
- **Java version per project.** The master reads it from the project
  (`java.version`, `maven.compiler.release`, Gradle toolchains or
  compatibility settings; default `JAVA_DEFAULT_VERSION`), downloads a matching
  JDK, and builds with `./mvnw` (or Maven `MAVEN_VERSION` when no wrapper is
  committed) or `./gradlew` (wrapper required). Tests are skipped
  (`-DskipTests` / `-x test`); run them in CI.
- **No Java in any image.** For every platform in `JAVA_DISTRIBUTIONS`
  (default: Temurin on x64, Zulu on arm64) the master looks up the newest JRE
  of that version from the vendor's API and writes its URL, SHA-256 and size
  into the signed manifest. A replica downloads the JRE for its own platform,
  rejects it unless the hash matches, caches it, and starts the jar on it.
  Rebuilding picks up the latest JRE patch release automatically.
- **Zero-downtime swaps.** The new JVM starts on the alternate port with
  `--server.address=127.0.0.1` and graceful shutdown. Set
  `HEALTH_PATH=/actuator/health/readiness` so traffic only moves once Spring
  reports ready. The old JVM gets up to 30 seconds to finish its requests.
  Two JVMs overlap during a swap, so `JAVA_OPTS` defaults to
  `-XX:MaxRAMPercentage=40`.
- **Requests go straight to the app.** No SSR disk cache is used for Spring
  applications.

The package contains just the boot jar. Multi-module builds must produce
exactly one runnable jar in `target/` or `build/libs/` at the repository root.

### Published images

GitHub Actions (`.github/workflows/docker.yml`) tests and builds every push
for `linux/amd64` and `linux/arm64`, with SBOM and provenance attestations:

All images are published to `themodcrafttmc/nexcore`, told apart by tag prefix:

| Tags | Role |
| --- | --- |
| `master-X.Y.Z`, `master-X.Y`, `master-latest` | Go master: webhooks, Bun builds, package registry |
| `replica-X.Y.Z`, `replica-X.Y`, `replica-latest` | Go replica: serves signed packages (no build tools) |
| `runner-X.Y.Z`, `runner-latest` | Legacy building runner, kept during migration |

The master and replica stay separate images on purpose: the replica contains no
git, compiler, Bun or package manager, so a compromised replica has no
toolchain to work with. The legacy runner also keeps publishing the
unprefixed `X.Y.Z` / `X.Y` / `latest` tags that existing deployments pull.

`main` publishes `master-edge`, `replica-edge`, `runner-edge` and
`<role>-sha-<commit>`. Pull requests are built but not pushed.

### Set up

```sh
docker build --target master  -t nexcore-master .
docker build --target replica -t nexcore-replica .
docker run --rm nexcore-master keygen   # or: go run ./core keygen
```

Master (one per installation):

```sh
docker run --name nexcore-master -p 8080:8080 -v nexcore-data:/var/lib/nexcore \
  -e MASTER_TOKEN='<replica-connection-secret>' \
  -e WEBHOOK_SECRET='<github-webhook-secret>' \
  -e GITHUB_TOKEN='<github-token>' \
  -e RELEASE_SIGNING_KEY='<from keygen>' \
  -e BUILD_TARGETS='owner/site@main,owner/docs@main' \
  nexcore-master
```

Replica (any number, per target):

```sh
docker run --name nexcore-site -p 80:80 -v nexcore-site:/var/lib/nexcore-replica \
  -e MASTER_URL='https://deploy.example.com' \
  -e MASTER_TOKEN='<replica-connection-secret>' \
  -e RELEASE_PUBLIC_KEY='<from keygen>' \
  -e GITHUB_REPOSITORY='owner/site' \
  -e GITHUB_BRANCH='main' \
  nexcore-replica
```

On startup the master builds every target that has no package yet; afterwards
each push builds once. Pushes arriving during a build of the same target
collapse into one follow-up build. `GET /health` shows each target's build
state. A replica that is offline fetches the newest package when it reconnects.

| Variable | Used by | Default | Purpose |
| --- | --- | --- | --- |
| `BUILD_TARGETS` | master | empty | `owner/repo[@branch]` list to build. Empty: relay deploy events only. |
| `BUILD_CONCURRENCY` | master | `2` | Builds running in parallel (different targets). |
| `BUILD_TIMEOUT_MINUTES` | master | `30` | Per-build time limit. |
| `BUILD_ENV_*` | master | none | Passed to builds without the prefix, e.g. `BUILD_ENV_NEXT_PUBLIC_API=…`. |
| `JAVA_DISTRIBUTIONS` | master | `linux-x64=temurin,linux-arm64=zulu` | Java vendor per replica platform; also which platforms Java packages support. |
| `JAVA_DEFAULT_VERSION` | master | `21` | Java version for projects that do not declare one. |
| `MAVEN_VERSION` | master | `3.9.16` | Maven for projects without `mvnw`, verified against Maven Central's SHA-512. |
| `RELEASE_SIGNING_KEY` | master | required with targets | Ed25519 private key (`keygen`). |
| `RELEASE_RETENTION` | master | `5` | Packages kept per target. |
| `DATA_DIR` | master | `/var/lib/nexcore` | Workspaces, Bun cache, and packages. Mount a volume. |
| `RELEASE_PUBLIC_KEY` | replica | required | Public key printed by `keygen` and by the master on startup. |
| `GITHUB_REPOSITORY` | replica | required | Which packages to serve, `owner/repo`. A label only: the replica never contacts GitHub. |
| `GITHUB_BRANCH` | replica | `main` | Branch to serve. |
| `FRAMEWORK_PORT` | replica | `3000` | SSR servers alternate between this port and the next one. |
| `HEALTH_PATH` | replica | unset | HTTP path that must return 2xx before traffic moves (e.g. `/actuator/health/readiness`); otherwise TCP. |
| `READY_TIMEOUT_SECONDS` | replica | `120` | How long a new release may take to become ready. |
| `JAVA_OPTS` | replica | `-XX:MaxRAMPercentage=40 -XX:+ExitOnOutOfMemoryError` | JVM options for Java releases. |
| `DATA_DIR` | replica | `/var/lib/nexcore-replica` | Unpacked releases and state. |

Other runtime variables set on a replica (for example `DATABASE_URL`) are
passed to the application server; NexCore's own secrets are removed first.

Build scripts run with Bun and without npm in the master image; scripts that
call `npm run …` or `npx …` internally should use `bun run …` / `bunx …`.

The Node master (`nextcli master`, image target `master-legacy`) and the
building `runner` remain available for gradual migration.

## Run the legacy master and runners

### Run the master

Generate two independent random secrets:

```sh
openssl rand -hex 32
openssl rand -hex 32
```

Build and start the public master:

```sh
docker build --target master-legacy -t nexcore-master-legacy .
docker run --name nexcore-master-legacy \
  -p 8080:8080 \
  -e MASTER_TOKEN='<runner-connection-secret>' \
  -e WEBHOOK_SECRET='<github-webhook-secret>' \
  nexcore-master-legacy
```

Expose port 8080 through HTTPS, then create a GitHub repository or organization webhook with:

- Payload URL: `https://deploy.example.com/webhooks/github`
- Content type: `application/json`
- Secret: the value of `WEBHOOK_SECRET`
- Events: push events only

`GET /health` returns the master status and current connection count. The webhook is accepted only when its HMAC-SHA256 signature is valid. Duplicate GitHub delivery IDs are ignored.

### Run local instances

Pull the published runner (AMD64 and ARM64):

```sh
docker pull themodcrafttmc/nexcore:0.9.2
```

Build the runner image:

```sh
docker build --target runner -t nexcore-runner .
```

Start one runner per deployment:

```sh
docker run --name nexcore-site \
  -p 8081:80 \
  -e MASTER_URL='https://deploy.example.com' \
  -e MASTER_TOKEN='<runner-connection-secret>' \
  -e GITHUB_URL='https://github.com/owner/repository.git' \
  -e GITHUB_TOKEN='<github-access-token>' \
  -e GITHUB_BRANCH='main' \
  nexcore-runner
```

The runner connects to the master before its initial deployment, then stays connected. A disconnected runner retries with exponential backoff up to 30 seconds. Pushes received while a build is already running are coalesced into one follow-up build at the newest revision.

For private networking, `MASTER_URL` can point directly at the master service (for example `http://master:8080`); only GitHub's webhook URL must be public.

### Gradual migration from polling

Existing runner configurations continue to work unchanged. In the default `DEPLOY_MODE=auto`, a runner uses the master when `MASTER_URL` is configured and falls back to the original Git polling watcher when it is absent.

Set `DEPLOY_MODE=poll` to keep a particular runner on polling during migration, even if a master URL is already available. Set `DEPLOY_MODE=master` when that runner must require the webhook master and should fail fast on missing master configuration.

## Configuration

| Variable | Used by | Default | Purpose |
| --- | --- | --- | --- |
| `MASTER_TOKEN` | both | master mode only | Shared bearer token authenticating runner event streams. |
| `WEBHOOK_SECRET` | master | required | Secret configured on the GitHub webhook. |
| `MASTER_PORT` | master | `8080` | HTTP listen port. |
| `WEBHOOK_MAX_BODY` | master | `1048576` | Maximum webhook body size in bytes. |
| `EVENT_HISTORY_SIZE` | master | `1000` | Recent deploy events retained for reconnect replay. |
| `MASTER_URL` | runner | optional | Base URL of the NexCore master. Its presence selects master mode when `DEPLOY_MODE=auto`. |
| `GITHUB_URL` | runner | required | HTTPS or SSH GitHub clone URL. |
| `GITHUB_REPOSITORY` | runner | derived | Optional explicit `owner/repository` routing identity. |
| `GITHUB_TOKEN` | runner | required | Token used to clone, pull, and optionally push preset changes. |
| `GITHUB_BRANCH` | runner | `main` | Branch to deploy and subscribe to. |
| `DEPLOY_MODE` | runner | `auto` | Select `master`, legacy `poll`, or automatic selection based on `MASTER_URL`. |
| `WATCH_INTERVAL` | runner | `60` | Legacy polling interval in seconds. Ignored in master mode. |
| `OUTPUT_DIR` | runner | `/usr/share/nginx/html` | Static output and SSR cache root. |
| `FRAMEWORK_PORT` | runner | `3000` | Internal framework server port. |
| `PUSH_TURBO_CONFIG` | runner | `false` | Opt in to legacy framework-config/turbo patching. Project files are read-only by default. |
| `COMMIT_TURBO_CHANGES` | runner | `true` | Commit and push preset changes. |

Use different values for `MASTER_TOKEN` and `WEBHOOK_SECRET`, store both as deployment secrets, and rotate both if either is disclosed.

## Commands

- `nextcli master` starts the webhook/event master.
- `nextcli watch` performs an initial deploy, then uses master events or legacy polling according to `DEPLOY_MODE`.
- `nextcli build` performs one deploy and exits the watcher path.
- `nexcore master` / `nexcore replica` run the Go master and replica.
- `nexcore keygen` prints a release key pair; `nexcore pubkey` derives the
  public key from `RELEASE_SIGNING_KEY`.
- Run the Go tests with `go test ./...` from the `core` directory; add
  `NEXCORE_NETWORK_TESTS=1` to also download and verify real Temurin and Zulu runtimes.

Run the control-plane tests with `npm test` from the `cli` directory.

## Runtime tool updates

The images pin Node 24.22.3 LTS and OpenResty `1.31.9.1-1-bookworm-fat` (NGINX
1.31.9 security fixes), both by digest, and apply Debian package updates during
builds. Rebuild with `--pull --no-cache` to pick up current Debian security
fixes; update the Dockerfile arguments explicitly when selecting a newer image.

The runner pins npm 12.2.3, Corepack 0.36.0, pnpm 12.15.0 and Yarn Classic
1.22.22 (kept for existing `yarn.lock` compatibility). npm 12.2.3 bundles the
patched undici 6.29.1 and ip-address 10.7.5. `runtime-tools/` installs serve
14.2.8 with compression 1.8.2 from a lockfile. The master image has no npm and
builds with Bun; the replica image has no package manager at all.

To refresh and check the tool dependencies using Node 24.22.1 or newer:

```sh
npm install --prefix runtime-tools --package-lock-only --ignore-scripts
npm ci --prefix runtime-tools --omit=dev --ignore-scripts
npm audit --prefix runtime-tools --omit=dev
npm test --prefix cli
(cd core && go test ./...)
```

NexCore's CLI and presets declare no application dependencies. Applications
built by NexCore retain their own dependency manifests and lockfiles and need
their own security updates. A clean npm audit does not cover Debian packages,
OpenResty, or undisclosed vulnerabilities; scan the rebuilt images as well.

See [dependency security status](docs/dependency-security.md) for current tool
versions, pending upstream fixes, and commands to rebuild with security updates.
