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

Each push is built exactly once and shipped as a signed runtime package to every
replica. No Docker image is built per site, and replicas never clone, install,
or build anything.

```text
GitHub ─signed webhook─▶ master (Go, no toolchains)          builders (no secrets)
                          ├ fetch source via GitHub API ──job──▶ builder-node  (Bun)
                          ├ split into jobs per platform ◀─pkg── builder-java  (JDK per job)
                          ├ sign the packages (Ed25519)          builder-go    (cross-compiles)
                          └ package registry                     builder-rust  (native)
                                  │ release event (SSE) + download
                ┌─────────────────┼─────────────────┐
                ▼                 ▼                 ▼
            replica A         replica B         replica C        (amd64 or arm64)
   verify signature + hash, pick the package for this CPU, start it on the
   alternate port, reload OpenResty, stop the old release: zero-downtime swaps
```

All roles are the same static Go binary (`core/`, standard library only):
`nexcore master`, `nexcore builder`, `nexcore scaler` (optional, starts
builders on demand) and `nexcore replica`.

### How it works

**The master decides what is built and signs it, but never builds.** Only
repositories in `BUILD_TARGETS` are released. The master downloads the source
of the pushed commit as a tarball through the GitHub API, detects the
framework without running anything from it, and splits the build into jobs:

| Project | Jobs | Package |
| --- | --- | --- |
| Static site (Vue, Astro, SvelteKit, Gatsby) | one, any Node builder | one `any` package |
| Node server (Next.js, Nuxt, Remix, Angular, SolidStart) | one per platform, on a builder **of that platform** | per platform (native addons) |
| Spring Boot (Maven / Gradle) | one, any Java builder | one jar + a pinned JRE per platform |
| Go | one per platform, any Go builder | per platform (cross-compiled, `CGO_ENABLED=0`) |
| Rust | one per platform, on a builder **of that platform** | per platform |

The platforms are the ones in the master's `REPLICA_PLATFORMS` (default
`linux-x64,linux-arm64`). A release is published once every job has
succeeded, with all packages in one signed manifest.

**Builders hold no secrets.** A builder connects out to the master with
`BUILDER_TOKEN` and long-polls `POST /builders/claim` for jobs matching its
kinds and platform. Each job comes with a one-time job token that only allows
downloading that job's source and uploading (or failing) its result; it stops
working when the job ends or times out. Builders never see `GITHUB_TOKEN` or
the signing key, so a malicious dependency script running in a build cannot
steal them or reach other repositories. It can at most affect the result of
the build it runs in. Run more builder containers to build more in parallel;
a job whose builder goes silent is reissued with a fresh token.

**Replicas only label what they want.** A replica's `GITHUB_REPOSITORY` and
`GITHUB_BRANCH` say which packages it wants. It never contacts GitHub, needs
no repository URL or token, and cannot add repositories to the build list.

| | Master | Builder | Replica |
| --- | --- | --- | --- |
| Secrets | `GITHUB_TOKEN`, signing key, all tokens | `BUILDER_TOKEN` | `MASTER_TOKEN`, public key |
| Runs repository code | never | yes, one job at a time per container | only the signed package |
| Toolchains | none (distroless image) | its kind only | Node (for SSR) or a pinned JRE |

**Notification is pushed, the package is pulled.** Each replica keeps one
outbound connection open to `GET /releases/events` (server-sent events). When a
release is published, the master sends a short `release` event to the replicas
of that repository and branch. The event is only a hint: the replica then asks
`GET /releases/latest`, verifies the signed manifest, and downloads the package
for its platform from `GET /releases/<id>/artifacts/<platform>` over plain HTTP.
This split means:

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
could make builders build any repository the GitHub token can read. The
explicit `BUILD_TARGETS` list closes that path.

**What building once gets you:**

- **One build per push, however many servers.** Ten replicas cost one build
  per platform and ten downloads of a finished, often few-MB package.
- **Identical code everywhere.** Every replica of a platform runs the same
  bytes, checked by hash.
- **Secrets, tools and build code kept apart.** The token and signing key live
  on a master that runs no build code; toolchains and `node_modules` live only
  on builders, which hold no secrets.
- **Parallel builds, collapsed pushes.** Different sites and platforms build
  concurrently on as many builders as you run, and quick successive pushes to
  one site collapse into one release.
- **Fast scaling and recovery.** A new or restarted replica serves within
  seconds from a ready package instead of building first.

Security properties:

- `GITHUB_TOKEN` and `RELEASE_SIGNING_KEY` exist only on the master, which runs
  no build code. Builders and replicas refuse to start if either is set.
- The master image is distroless: one static binary, CA certificates, a
  non-root user, and no shell, package manager, git or toolchain.
- NexCore secrets are removed from the environment at startup, so build
  scripts and SSR servers never see them. Each build job runs in a fresh
  directory with its own `HOME` and only the variables it needs.
- Bun does not run dependency lifecycle scripts unless the project lists them in
  `trustedDependencies`.
- Replicas pin `RELEASE_PUBLIC_KEY`. A package is rejected unless its manifest
  signature is valid, its SHA-256 and size match, it targets this replica's
  repository/branch, platform and Node module ABI, and it is not older than the
  running release. A compromised network path or proxy cannot inject code.
- Packages contain the build output and the runtime code it needs, never the
  source tree, `.git`, build caches, or dev dependencies.
- The replica image contains no git, npm, package manager, compiler, or Node
  CLI. Nothing is downloaded at runtime except a Java runtime pinned by hash in
  the signed manifest. Packages are unpacked by Go code that rejects absolute
  paths, `..`, device files, and symlinks leaving the release directory.
- Each release gets its own directory and web root; a rejected or failing
  release never replaces the one being served.

What remains trusted: a compromised builder (or a malicious dependency inside
a build) can still produce a manipulated package for the job it runs, and the
master signs what builders return. Builders keep download caches
(`BUILDER_CACHE`) between jobs for speed; run separate builders for
repositories that should not share a cache, or set `BUILDER_CACHE=false`.
Keep the master's webhook port behind HTTPS, and rotate `RELEASE_SIGNING_KEY`
(redeploying replicas with the new public key) if the master is ever
compromised.

### Git submodules

Submodules are filled in by the master, so builders still never contact GitHub.
For every entry in `.gitmodules`, the master asks the GitHub API which commit the
superproject pins at that path, downloads that repository at exactly that
commit with its `GITHUB_TOKEN`, and recurses into nested submodules (up to 5
levels). Builders receive the combined tree.

- Submodule URLs may be absolute (`https://github.com/…`, `git@github.com:…`)
  or relative to the superproject (`../lib.git`). Only GitHub-hosted
  submodules are supported.
- `GITHUB_TOKEN` needs read access to every submodule repository (for a
  fine-grained token: add those repositories with **Contents: read**).
- Paths leaving the repository, missing pins, and non-GitHub URLs fail the
  release with a message naming the submodule.

### Running builders

The master never starts builders. A builder is a long-running container that
you run like any other service (`docker run`, compose, systemd, a Kubernetes
Deployment). It connects out to `MASTER_URL`, long-polls for jobs, and builds
one job at a time; when idle it only holds that open request.

- **Scale** by running more builder containers of a kind, on any host that
  can reach the master. Jobs go to whichever matching builder asks first.
- **Platforms:** Node servers and Rust need a builder on each architecture in
  `REPLICA_PLATFORMS`; Go, Java and static sites can be built by any builder
  of their kind.
- **Availability:** a builder can be restarted or removed at any time. A job
  whose builder disappears is reissued to another builder after its timeout.
  `/health` lists connected builders and jobs waiting for one.

The master deliberately cannot launch containers: that would need the Docker
socket or cluster credentials on the internet-facing component that also holds
the signing key.

#### Starting builders on demand: the scaler

`nexcore scaler` is a third, optional container that runs on a builder host
next to its Docker socket:

```text
master ──GET /builders/demand──▶ scaler ──Docker API──▶ one-job builder containers
(no socket, unchanged)           (per builder host)      (exit after their job)
```

Every few seconds (`SCALER_INTERVAL_SECONDS`) it reads the master's demand:
queued and running jobs by kind and platform. It then starts the missing
builders, up to `SCALER_MAX` per kind (default `node=2,java=1,go=1,rust=1`).
It only starts builders for jobs this host can build: jobs for any platform,
cross-compiled jobs, and native jobs for its own architecture. For several
architectures, run one scaler per architecture.

Builders it starts run with `BUILDER_ONCE=true`: they build one job in a fresh
container and exit, and Docker removes them. No build can leave anything
behind for the next one. A started builder that never gets a job exits after
`BUILDER_IDLE_EXIT_SECONDS` (default 120). Containers run with all
capabilities dropped and `no-new-privileges`, optionally with a memory limit
(`SCALER_BUILDER_MEMORY_MB`).

The scaler holds `BUILDER_TOKEN` (to read demand and hand to builders) and the
Docker socket, which is root on its host. It exposes no port and refuses
`GITHUB_TOKEN`, the signing key, `WEBHOOK_SECRET` and `MASTER_TOKEN`. Run it on
builder hosts, not on the master's host.

#### Shared caches

All builders on a host can share one download cache: mount one volume and
point `BUILDER_CACHE_DIR` at it. The scaler does this automatically with
`SCALER_CACHE_VOLUME` (default `nexcore-builder-cache`). Every job still gets
its own fresh `node_modules` (and Maven/Gradle/Go/Cargo work directories);
only the downloaded packages are shared:

- Bun's install cache is content addressed and safe for concurrent installs;
  installs link from it instead of downloading again.
- Maven runs with file locking (`aether.syncContext.named.factory=file-lock`),
  so parallel builds can share one local repository. Gradle, Go modules and
  Cargo lock their caches themselves.

A shared cache is also shared trust: a malicious package written into it by one
build could be picked up by later builds of other repositories. Use separate
cache volumes for repositories that must not trust each other, or
`SCALER_CACHE_VOLUME=none` (or `BUILDER_CACHE=false`) for fully isolated
builds.

Upgrading from 0.9 runners or the Node master? Follow the
[migration guide](docs/migration-0.10.md); sites can be moved one at a time.

### Spring Boot backends

Spring Boot applications (Maven or Gradle) are built by `builder-java`. Add the
repository to `BUILD_TARGETS` like any other; it is detected by the Spring Boot
plugin or parent in `pom.xml` / `build.gradle(.kts)`.

- **Build once, run on any CPU.** The boot jar is built once. A jar is platform
  independent, so the same signed package runs on amd64 and arm64 replicas.
- **Java version per project.** The master reads it from the project
  (`java.version`, `maven.compiler.release`, Gradle toolchains or
  compatibility settings; default `JAVA_DEFAULT_VERSION`) and passes it with
  the job. The builder downloads a matching, hash-verified JDK and builds with
  `./mvnw` (or Maven `MAVEN_VERSION` when no wrapper is committed) or
  `./gradlew` (wrapper required). Tests are skipped (`-DskipTests` /
  `-x test`); run them in CI.
- **No Java in any image.** For every platform in `REPLICA_PLATFORMS`, with the
  vendor from `JAVA_DISTRIBUTIONS` (default: Temurin on x64, Zulu on arm64),
  the master looks up the newest JRE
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

The package contains just the boot jar. Without a module, the build must
produce exactly one runnable jar in `target/` or `build/libs/` at the
repository root.

**Several services in one repository.** Name each Maven or Gradle module as a
target of its own: `owner/repo@branch#module`, where the module is its directory
(`my-api` or `services/my-api`). A push builds every target of that branch, and
each module has its own releases, history and `/health` entry.

- The master needs `BUILD_TARGETS='owner/repo@main#my-api,owner/repo@main#web'`;
  the replica that runs a module needs `GITHUB_MODULE=my-api`. A replica refuses
  a release of another module.
- The builder runs Maven with `-pl <module> -am` or the Gradle task
  `:<module>:bootJar`, and expects one runnable jar in the module's `target/`
  or `build/libs/`.
- Framework and Java version are read from the root build file.
- In `TARGET_BUILD_ENV`, use the full target key, including `#module`.
- Update the master, builders and replicas together before using modules. A
  master refuses packages from a builder that does not support them.

### Go and Rust services

Go (`go.mod`) and Rust (`Cargo.toml`) services are built by `builder-go` and
`builder-rust` into a single binary that replicas run as `./app` behind
OpenResty. The service must listen on `127.0.0.1:$PORT` (`HOST=127.0.0.1` is
set too); use `HEALTH_PATH` on the replica for an HTTP readiness check.

- **Go:** builds the `main` package at the module root, or the only directory
  under `cmd/`, with `CGO_ENABLED=0`. One Go builder cross-compiles a static
  binary for every platform in `REPLICA_PLATFORMS`. A newer Go version
  required by `go.mod` is fetched automatically (`GOTOOLCHAIN=auto`, checksum
  verified).
- **Rust:** builds the package's binary (or its only `[[bin]]`) with
  `cargo build --release`, adding `--locked` when `Cargo.lock` is committed.
  Rust is built natively, so run a `builder-rust` on each replica
  architecture. Workspaces are not supported yet. `rust-toolchain.toml` is
  honored.
- **Assets:** `public/`, `static/`, `templates/`, `web/` and `assets/`
  directories are shipped next to the binary when present.

### Published images

GitHub Actions (`.github/workflows/docker.yml`) tests and builds every push
for `linux/amd64` and `linux/arm64`, with SBOM and provenance attestations:

All images are published to `themodcrafttmc/nexcore`, told apart by tag prefix:

| Tags | Role |
| --- | --- |
| `master-X.Y.Z`, `master-X.Y`, `master-latest` | Go master: webhooks, job queue, package registry, signing (distroless) |
| `builder-node-X.Y.Z`, `builder-node-latest` | Builder for Node frameworks (Bun) |
| `builder-java-X.Y.Z`, `builder-java-latest` | Builder for Spring Boot (JDK downloaded per job) |
| `builder-go-X.Y.Z`, `builder-go-latest` | Builder for Go services (cross-compiles) |
| `builder-rust-X.Y.Z`, `builder-rust-latest` | Builder for Rust services (native) |
| `scaler-X.Y.Z`, `scaler-latest` | Optional scaler: starts one-job builders on demand (distroless) |
| `replica-X.Y.Z`, `replica-X.Y`, `replica-latest` | Go replica: serves signed packages (no build tools) |
| `runner-X.Y.Z`, `runner-latest` | Legacy building runner, kept during migration |

Roles stay separate images on purpose: the master runs no build code and has
no toolchain, builders hold no secrets, and the replica contains no git,
compiler, Bun or package manager, so a compromised container has as little as
possible to work with. The legacy runner also keeps publishing the
unprefixed `X.Y.Z` / `X.Y` / `latest` tags that existing deployments pull.

`main` publishes `master-edge`, `replica-edge`, `runner-edge` and
`<role>-sha-<commit>`. Pull requests are built but not pushed.

### Set up

```sh
docker run --rm themodcrafttmc/nexcore:master-latest keygen   # or: go run ./core keygen
```

Master (one per installation):

```sh
docker run --name nexcore-master -p 8080:8080 -v nexcore-data:/var/lib/nexcore \
  -e MASTER_TOKEN='<replica-connection-secret>' \
  -e WEBHOOK_SECRET='<github-webhook-secret>' \
  -e BUILDER_TOKEN='<builder-connection-secret>' \
  -e GITHUB_TOKEN='<github-token>' \
  -e RELEASE_SIGNING_KEY='<from keygen>' \
  -e BUILD_TARGETS='owner/site@main,owner/api@main' \
  -e REPLICA_PLATFORMS='linux-x64,linux-arm64' \
  themodcrafttmc/nexcore:master-latest
```

Builders (one or more per kind you build; Node and Rust on every replica
architecture). They need only the master URL and `BUILDER_TOKEN`:

```sh
for kind in node java go rust; do
  docker run -d --name nexcore-builder-$kind --restart unless-stopped \
    -v nexcore-builder-$kind:/var/lib/nexcore-builder \
    -e MASTER_URL='https://deploy.example.com' \
    -e BUILDER_TOKEN='<builder-connection-secret>' \
    themodcrafttmc/nexcore:builder-$kind-latest
done
```

Replica (any number, per target):

```sh
docker run --name nexcore-site -p 80:80 -v nexcore-site:/var/lib/nexcore-replica \
  -e MASTER_URL='https://deploy.example.com' \
  -e MASTER_TOKEN='<replica-connection-secret>' \
  -e RELEASE_PUBLIC_KEY='<from keygen>' \
  -e GITHUB_REPOSITORY='owner/site' \
  -e GITHUB_BRANCH='main' \
  themodcrafttmc/nexcore:replica-latest
```

On startup the master releases every target that has no package yet;
afterwards each push is released once. Pushes arriving during a release of the
same target collapse into one follow-up. `GET /health` shows each target's
state and jobs (including jobs waiting for a builder of some kind or platform)
and the connected builders. A replica that is offline fetches the newest
package when it reconnects. If no builder takes a job within twice
`BUILD_TIMEOUT_MINUTES`, the release fails with a message naming the missing
kind and platform.

| Variable | Used by | Default | Purpose |
| --- | --- | --- | --- |
| `BUILD_TARGETS` | master | empty | `owner/repo[@branch][#module]` list to build. Empty: relay deploy events only. |
| `TARGET_BUILD_ENV` | master | empty | JSON of build variables per target, on top of `BUILD_ENV_*`: `{"owner/site@dev":{"SITE_ORIGIN":"https://beta.example"}}`. |
| `BUILDER_TOKEN` | master, builder | required with targets | Secret builders use to claim jobs. Distinct from all other secrets. |
| `REPLICA_PLATFORMS` | master | `linux-x64,linux-arm64` | Platforms to build for. Native jobs need a builder of each. |
| `BUILD_CONCURRENCY` | master | `4` | Releases in progress at once (different targets). |
| `BUILD_TIMEOUT_MINUTES` | master | `30` | Per-job time limit; a release may wait twice as long for builders. |
| `BUILD_ENV_*` | master | none | Sent with jobs to builders without the prefix, e.g. `BUILD_ENV_NEXT_PUBLIC_API=…`. |
| `JAVA_DISTRIBUTIONS` | master, builder | `linux-x64=temurin,linux-arm64=zulu` | Java vendor per platform: JREs pinned by the master, JDKs used by builders. |
| `JAVA_DEFAULT_VERSION` | master | `21` | Java version for projects that do not declare one. |
| `RELEASE_SIGNING_KEY` | master | required with targets | Ed25519 private key (`keygen`). |
| `RELEASE_RETENTION` | master | `5` | Releases kept per target. |
| `DATA_DIR` | master | `/var/lib/nexcore` | Package registry and temporary sources. Mount a volume. |
| `MASTER_URL` | builder | required | Where to claim jobs. |
| `BUILDER_KINDS` | builder | set by the image | `node`, `java`, `go` and/or `rust`. |
| `BUILDER_NAME` | builder | hostname | Shown on `/health` and in logs. |
| `BUILDER_CACHE` | builder | `true` | Keep Bun, Maven, Gradle, Go and Cargo caches between jobs. `false` isolates every job. |
| `BUILDER_CACHE_DIR` | builder | `$DATA_DIR/cache` | Cache location; point several builders at one mounted volume to share it. |
| `BUILDER_ONCE` | builder | `false` | Exit after one job (set by the scaler). |
| `BUILDER_IDLE_EXIT_SECONDS` | builder | `0` (`120` with `BUILDER_ONCE`) | Exit after this long without a job. |
| `MASTER_URL` | scaler | required | Where to read demand. |
| `SCALER_MAX` | scaler | `node=2,java=1,go=1,rust=1` | Most builders of each kind running at once on this host. |
| `SCALER_IMAGE` | scaler | `themodcrafttmc/nexcore:builder-{kind}-latest` | Builder image; `{kind}` is replaced. Pin a version in production. |
| `SCALER_BUILDER_MASTER_URL` | scaler | `MASTER_URL` | Master URL as builders reach it, if different. |
| `SCALER_NETWORK` | scaler | none | Docker network to attach builders to. |
| `SCALER_CACHE_VOLUME` | scaler | `nexcore-builder-cache` | Volume shared by the builders it starts; `none` disables. |
| `SCALER_BUILDER_MEMORY_MB` | scaler | none | Memory limit per builder container. |
| `SCALER_INTERVAL_SECONDS` | scaler | `5` | How often demand is checked. |
| `SCALER_NAME` | scaler | hostname | Labels the containers this scaler owns. |
| `DOCKER_SOCKET` | scaler | `/var/run/docker.sock` | Docker Engine socket. |
| `MAVEN_VERSION` | builder | `3.9.16` | Maven for projects without `mvnw`, verified against Maven Central's SHA-512. |
| `DATA_DIR` | builder | `/var/lib/nexcore-builder` | Job directories and caches. |
| `RELEASE_PUBLIC_KEY` | replica | required | Public key printed by `keygen` and by the master on startup. |
| `GITHUB_REPOSITORY` | replica | required | Which packages to serve, `owner/repo`. A label only: the replica never contacts GitHub. |
| `GITHUB_BRANCH` | replica | `main` | Branch to serve. |
| `GITHUB_MODULE` | replica | unset | Maven or Gradle module to serve, as named after `#` in `BUILD_TARGETS`. |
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
- `nexcore master` / `nexcore builder` / `nexcore scaler` / `nexcore replica`
  run the Go master, a builder, the optional scaler and a replica.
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
14.2.8 with compression 1.8.2 from a lockfile. The master image is distroless
(no package manager or toolchain), `builder-node` builds with Bun and has no
npm, and the replica image has no package manager at all.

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
