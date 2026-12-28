# Migrating to 0.10: build once, serve signed packages

This guide moves an existing NexCore setup (Node master + building runners, or
polling runners) to the 0.10 layout:

```text
before                                   after
──────                                   ─────
Node master ── events ──▶ runner A       Go master ◀──jobs/packages──▶ builders (no secrets)
                    └──▶ runner B          │ signs, only place with GITHUB_TOKEN
every runner: GITHUB_TOKEN, git,           └──releases──▶ replica A, replica B
npm/pnpm/yarn, builds the site itself    replicas: no token, no git, no build tools
```

You can migrate **one site at a time**. The Go master is a drop-in replacement
for the Node master: it keeps the same webhook URL, `WEBHOOK_SECRET`,
`MASTER_TOKEN` and `/events` stream, so unmigrated runners keep working against
it unchanged.

## Images

| Role | Image |
| --- | --- |
| Go master | `themodcrafttmc/nexcore:master-0.10.0` |
| Builders | `themodcrafttmc/nexcore:builder-node-0.10.0`, `builder-java-…`, `builder-go-…`, `builder-rust-…` |
| Go replica | `themodcrafttmc/nexcore:replica-0.10.0` |
| Legacy runner (kept during migration) | `themodcrafttmc/nexcore:runner-0.10.0` (also `:0.10.0`, `:latest`) |

The `-0.10.0` tags appear once `v0.10.0` is tagged. Until then, `master-edge` /
`replica-edge` (and `builder-*-edge`) track `main`. You can also build locally
with `docker build --target master|builder-node|…|replica .`.

## Before you start

- **Builders for every replica architecture you run.** Set the master's
  `REPLICA_PLATFORMS` to the platforms your replicas use. Node servers (Next.js,
  Nuxt, …) and Rust are built natively, so they need a builder of each platform;
  Go cross-compiles, and static sites and Java are platform independent.
- **Builds use Bun.** Read [Build changes](#build-changes) and check each site
  builds with Bun before you switch it.
- **Build-time variables move to the master.** Anything a build reads (for
  example `NEXT_PUBLIC_*`, `VITE_*`) must be set on the master as `BUILD_ENV_*`;
  it is sent to builders with each job. See the [variable mapping](#variable-mapping).

## Step 1: Generate the release signing key

```sh
docker run --rm themodcrafttmc/nexcore:master-0.10.0 keygen
```

This prints two lines:

- `RELEASE_SIGNING_KEY=…` is secret and goes on the master only. Store it like
  `GITHUB_TOKEN`.
- `RELEASE_PUBLIC_KEY=…` is public and goes on every replica.

The master also prints the public key on every start.

## Step 2: Replace the Node master with the Go master

Keep the same host, port, webhook URL, `MASTER_TOKEN` and `WEBHOOK_SECRET`, so
GitHub's webhook and existing runners don't need changes. Add the release
settings and a volume:

```sh
docker stop nexcore-master && docker rm nexcore-master
docker run -d --name nexcore-master --restart unless-stopped \
  -p 8080:8080 \
  -v nexcore-data:/var/lib/nexcore \
  -e MASTER_TOKEN='<same as before>' \
  -e WEBHOOK_SECRET='<same as before>' \
  -e BUILDER_TOKEN='<new random secret>' \
  -e GITHUB_TOKEN='<github token>' \
  -e RELEASE_SIGNING_KEY='<from step 1>' \
  -e BUILD_TARGETS='owner/site@main' \
  -e REPLICA_PLATFORMS='linux-x64' \
  themodcrafttmc/nexcore:master-0.10.0
```

- Start `BUILD_TARGETS` with the first site you migrate; add the others as you go.
- The master image is distroless and runs as UID 65532. Use a named volume as
  shown; for a bind mount, `chown 65532:65532` the directory first.
- The master never builds. Until a builder connects (step 2b), its jobs wait;
  `curl https://deploy.example.com/health` shows them:

  ```json
  {"ok":true,"clients":2,"replicas":0,
   "builds":{"owner/site@main":{"state":"building",
     "jobs":[{"platform":"linux-x64","kind":"node","state":"queued"}]}},
   "builders":[]}
  ```

  `state` is `queued`, `building`, `idle` (with the published release) or
  `failed` (with the error).

## Step 2b: Start builders

Run a builder for each kind your sites use: `node` for frontends, `java` for
Spring Boot, `go`, `rust`. They can run on the master's host or anywhere that
reaches it, and need only two variables:

```sh
docker run -d --name nexcore-builder-node --restart unless-stopped \
  -v nexcore-builder-node:/var/lib/nexcore-builder \
  -e MASTER_URL='https://deploy.example.com' \
  -e BUILDER_TOKEN='<from step 2>' \
  themodcrafttmc/nexcore:builder-node-0.10.0
```

Instead of always-on builders you can run one `nexcore scaler` per builder
host. It starts a fresh one-job builder per queued job, up to `SCALER_MAX`,
with a shared download cache. See "Starting builders on demand" in the README
and `compose.example.yml`.

The builder appears under `"builders"` on `/health` and picks up the waiting
job; `docker logs -f nexcore-builder-node` shows the build output. Builders
refuse to start if `GITHUB_TOKEN`, `RELEASE_SIGNING_KEY`, `WEBHOOK_SECRET` or
`MASTER_TOKEN` is set. For several replica architectures, run Node and Rust
builders on each architecture (for example an arm64 host and an amd64 host).

Existing runners now receive their push events from the Go master and keep
building exactly as before.

## Step 3: Start a replica next to the runner

Run the replica on a spare port while the old runner keeps serving:

```sh
docker run -d --name nexcore-site-new --restart unless-stopped \
  -p 8082:80 \
  -v nexcore-site:/var/lib/nexcore-replica \
  -e MASTER_URL='https://deploy.example.com' \
  -e MASTER_TOKEN='<same as before>' \
  -e RELEASE_PUBLIC_KEY='<from step 1>' \
  -e GITHUB_REPOSITORY='owner/site' \
  -e GITHUB_BRANCH='main' \
  -e DATABASE_URL='…'   `# plus any other runtime variables the app needs` \
  themodcrafttmc/nexcore:replica-0.10.0
```

Do **not** pass `GITHUB_TOKEN`: the replica refuses to start with it.

Expected log lines:

```text
[replica] connected to master for owner/site@main
[replica] signature valid: owner/site@main 1a2b3c4d5e6f (nextjs, 14.2 MB)
[replica] serving nextjs 1a2b3c4d5e6f on OpenResty -> :3000
```

Compare `http://<host>:8082` with the old runner: pages, assets, API routes,
SSR pages. Push a commit and confirm the replica picks it up. Later deploys
alternate between ports 3000 and 3001 internally; that's the zero-downtime swap.

## Step 4: Switch traffic and remove the runner

Point your load balancer or DNS at the replica, or swap the containers on the
original port:

```sh
docker stop nexcore-site && docker rm nexcore-site
docker stop nexcore-site-new && docker rm nexcore-site-new
docker run -d --name nexcore-site … -p 8081:80 … themodcrafttmc/nexcore:replica-0.10.0
```

The named volume keeps the verified release, so the replacement container
serves immediately without downloading it again.

Repeat steps 3–4 for each site, adding it to `BUILD_TARGETS` first.

## Step 5: Rotate the GitHub token

During the old setup, `GITHUB_TOKEN` lived on every runner. Once the last
runner is gone:

1. Create a new **fine-grained** token limited to the repositories in
   `BUILD_TARGETS` (plus any repositories they use as git submodules), with
   only **Contents: read**. The Go master never pushes.
2. Put it on the master, restart it, and revoke the old token.

## Variable mapping

| Runner (old) | Now | Notes |
| --- | --- | --- |
| `GITHUB_URL` | master: `BUILD_TARGETS=owner/repo@branch`; replica: `GITHUB_REPOSITORY` | Replicas also accept `GITHUB_URL`. |
| `GITHUB_TOKEN` | **master only** | Replicas refuse it. |
| `GITHUB_BRANCH` | replica: `GITHUB_BRANCH`; master: `@branch` in `BUILD_TARGETS` | |
| `MASTER_URL`, `MASTER_TOKEN` | unchanged (replica) | |
| `DEPLOY_MODE`, `WATCH_INTERVAL` | removed | Replicas are always driven by the master; there is no polling. |
| `OUTPUT_DIR` | removed | Each release gets its own web root under `DATA_DIR`. |
| `FRAMEWORK_PORT` | unchanged (replica) | Uses this port and the next one. |
| `PUSH_TURBO_CONFIG`, `COMMIT_TURBO_CHANGES` | not supported | The master never modifies or pushes to your repository. |
| build-time vars (`NEXT_PUBLIC_*`, …) | master: `BUILD_ENV_<NAME>` | `BUILD_ENV_NEXT_PUBLIC_API=…` is passed to the build as `NEXT_PUBLIC_API`. |
| runtime vars (`DATABASE_URL`, …) | replica, unchanged | Passed to the app server. NexCore's own secrets are removed first. |
| — | master: `RELEASE_SIGNING_KEY`, `BUILDER_TOKEN`, `BUILD_TARGETS`, `REPLICA_PLATFORMS`, `DATA_DIR` volume | New. |
| — | builders: `MASTER_URL`, `BUILDER_TOKEN` | New. |
| — | replica: `RELEASE_PUBLIC_KEY`, `DATA_DIR` volume | New. |

## Build changes

`builder-node` installs and builds with Bun (`bun install`, `bun run build`),
and contains no npm.

- **Lockfiles.** Bun reads `package-lock.json` and `yarn.lock` (and recent
  `pnpm-lock.yaml`) and migrates them, but without a `bun.lock` the install is
  not frozen to exact versions. Commit a `bun.lock` (run `bun install` locally)
  for reproducible builds.
- **Install scripts.** Bun runs dependency `postinstall` scripts only for
  packages listed in `trustedDependencies` (plus Bun's built-in list, which
  covers common ones such as `esbuild` and `sharp`). If something works only
  after its install script, add it:

  ```json
  { "trustedDependencies": ["prisma", "@prisma/client"] }
  ```

  Generators like `prisma generate` are best run from the `build` script.
- **Scripts calling npm.** `npm run x` or `npx tool` inside `package.json`
  scripts fails on the builder; use `bun run x` / `bunx tool`.
- **Package size.** Replicas receive only the build output and the runtime code
  it needs. For small packages without `node_modules`:
  - Next.js: set `output: "standalone"` in `next.config.*`. NexCore no longer
    patches this for you; without it, production dependencies are shipped.
  - Nuxt / SolidStart (`.output`) and static sites (Vue, Astro, SvelteKit,
    Gatsby) are already self-contained.
  - Remix and Angular SSR ship production dependencies (no dev dependencies).

Check a site before migrating it:

```sh
git clone https://github.com/owner/site && cd site
bun install && NODE_ENV=production bun run build
```

## Migrating from tmx-exio-build (Spring Boot)

exio built each Spring Boot backend on every server. With 0.10 a
`builder-java` builds it once and replicas only run the jar, on a Java runtime
the master pins per platform.

1. Start a `builder-java` (step 2b) and add the backend to the master's
   `BUILD_TARGETS`, e.g.
   `BUILD_TARGETS='owner/site@main,owner/api@main'`. Check `/health` until its
   build is `idle` with a release.
2. Start a replica for it next to the exio container (step 3 above) with
   `GITHUB_REPOSITORY=owner/api`, `HEALTH_PATH=/actuator/health/readiness`
   and the application's runtime variables (`SPRING_DATASOURCE_URL`, …).
   Size the container for two overlapping JVMs.
3. Switch traffic and remove the exio container (step 4 above).

| exio | NexCore 0.10 | Notes |
| --- | --- | --- |
| `REPO_URL` / `GITHUB_URL` | master: `BUILD_TARGETS`; replica: `GITHUB_REPOSITORY` | GitHub over HTTPS with the master's `GITHUB_TOKEN`; SSH remotes and non-GitHub hosts are not supported. |
| `GITHUB_BRANCH` | `@branch` in `BUILD_TARGETS`; replica `GITHUB_BRANCH` | |
| `PORT_A` / `PORT_B` | `FRAMEWORK_PORT` | Uses this port and the next one. |
| `PROXY_PORT` | container port 80 | Map it with `-p`. |
| `HEALTH_PATH` | `HEALTH_PATH` | Same meaning. |
| `HEALTH_TIMEOUT_MS` | `READY_TIMEOUT_SECONDS` | |
| `DRAIN_MS` | fixed | 5 s handover, then up to 30 s graceful stop. |
| `BUILD_TIMEOUT_MS` | master `BUILD_TIMEOUT_MINUTES` | |
| JDK, Maven in the image | `builder-java` downloads a verified JDK per job | |
| `JAVA_BIN`, JDK in the image | automatic | Java version from the project; JRE pinned in the signed manifest. |
| fixed `-Xms256m -Xmx512m` | `JAVA_OPTS` | Default `-XX:MaxRAMPercentage=40 -XX:+ExitOnOutOfMemoryError`. |
| `BACKEND_FRAMEWORK` | automatic | Maven is preferred when a repository has both build files. |
| `NGINX_*`, `DATA_DIR` | managed by the replica image | |
| `DEPLOY_MODE`, `WATCH_INTERVAL` | removed | Always driven by the master. |

Gradle projects must commit the Gradle wrapper. Maven projects without `mvnw`
are built with Maven `MAVEN_VERSION`.

## Troubleshooting

| Log message | Cause | Fix |
| --- | --- | --- |
| `replicas must not hold GITHUB_TOKEN` | Old runner variables copied to the replica | Remove `GITHUB_TOKEN` (and `WEBHOOK_SECRET`, `RELEASE_SIGNING_KEY`) from the replica. |
| `master rejected MASTER_TOKEN` | Token differs from the master's | Use the same `MASTER_TOKEN`. |
| `no builder took node/linux-arm64 within …` | No connected builder of that kind and platform | Start one (step 2b) on that architecture, or remove the platform from `REPLICA_PLATFORMS`. |
| `builders must not hold GITHUB_TOKEN` | Master variables copied to a builder | Builders need only `MASTER_URL` and `BUILDER_TOKEN`. |
| `master rejected BUILDER_TOKEN` | Token differs from the master's | Use the same `BUILDER_TOKEN`. |
| `no release published for owner/site@main yet` | Target missing from `BUILD_TARGETS`, or first build still running/failed | Check `/health` and the master logs. |
| `release signature is invalid` | `RELEASE_PUBLIC_KEY` doesn't match the master's key | Copy the key the master prints on start. |
| `release was built for linux-x64, this replica is linux-arm64` | Architecture mismatch | Run master and replicas on the same architecture. |
| `release was built for Node module ABI …` | Node major mismatch (custom images) | Use the same Node major on both. |
| `expected exactly one runnable jar in target` | Multi-module build or extra jars at the root | Name the module in `BUILD_TARGETS` (`owner/repo@main#module`), or produce a single boot jar in `target/` or `build/libs/`. |
| `release pins no Java runtime for linux-…` | Replica platform missing from the master's `JAVA_DISTRIBUTIONS` | Add the platform on the master and rebuild. |
| `… build produced no dist/standalone/server.js` (or similar) | Build output not where the preset expects it | Check the build locally; for Next.js see `output: "standalone"`. |
| `app server exited before listening` | The app crashed on start, often a missing runtime variable | Check the `[app:3000]` log lines; add the variable to the replica. |

A rejected or failing release never replaces the one being served: the replica
logs `release not applied: …` and keeps serving the current release.

## Rolling back

- **A site:** start the old runner image again (`themodcrafttmc/nexcore:0.9.2`
  or `:runner-0.10.0`) with its old variables and switch traffic back. It works
  with the Go master.
- **The master:** the Node master is still available as the `master-legacy`
  build target. Packages stored on the volume are unaffected, and replicas
  resume when the Go master returns.

## After migration

When no runner is left, the legacy runner image, the Node master and most of
`cli/` can be removed. NexCore then consists of two images: `master-*` and
`replica-*`.
