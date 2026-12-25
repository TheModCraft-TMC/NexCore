# Dependency security status

OpenResty rechecked: 2026-12-02. npm audit baseline: 2026-11-19.

The CLI and nine framework presets declare no production or development npm
dependencies. NexCore's own third-party JavaScript tools are installed by the
Dockerfile; deployed applications retain their own manifests and lockfiles.

## 0.10.0 (merge of 0.9.1 and 0.9.2)

Checked 2026-12-25 against the npm registry and Docker Hub.

| Tool | 0.10.0 pin | Notes |
| --- | --- | --- |
| Node.js | 24.22.3 LTS, digest-pinned | Shared by master, replica and runner images |
| OpenResty | 1.31.9.1-1-bookworm-fat, digest-pinned | amd64 and arm64 |
| npm (runner, manifests) | 12.2.3 | Bundles undici 6.29.1 and ip-address 10.7.5; the 0.9.1 replacement of these bundled copies was removed because it would now downgrade ip-address |
| serve (runner) | 14.2.8 via `runtime-tools/` lockfile | compression 1.8.2; `npm audit` reports 0 vulnerabilities |
| pnpm (runner) | 12.15.0 | Newer releases exist: 12.30.1, and 11.29.1 on the 11 line |
| Corepack | 0.36.0 | 0.37.0 available |
| Bun (master) | 1.3.4 | Not yet digest-pinned |
| Go (build only) | 1.27 | Not yet digest-pinned; the binary uses only the standard library |

The master image contains no npm (builds use Bun) and the replica image contains
no package manager, so the bundled glob/minimatch findings below only affect
the legacy runner.

## Updates

| Tool | Previous | Updated |
| --- | --- | --- |
| Node.js | 24.20.0 | 24.22.3 |
| npm (both image targets and all manifests) | 12.0.2 | 12.2.3 |
| serve | 14.2.6 | 14.2.8 |
| pnpm | 11.24.0 | 11.28.13 |
| Corepack | inherited from Node image | explicitly pinned to 0.36.0 |
| OpenResty runner image | 1.31.1.1-2-bookworm-fat | 1.31.9.1-1-bookworm-fat |

Node 24.22.3 includes the [November security fixes](https://nodejs.org/en/blog/release/v24.22.3).
Both image targets now apply available Debian package upgrades at build time.
Rebuild with fresh base images and without cached install layers to receive them:

```sh
docker build --pull --no-cache --target master -t nexcore-master .
docker build --pull --no-cache --target runner -t nexcore-runner .
```

## Findings and pending fixes

| Dependency | Finding | Status / next action |
| --- | --- | --- |
| [compression](https://npmscan.com/package/compression), via serve | CVE-2026-87776, high; fixed in 1.8.2 | Fixed: serve 14.2.8 pins compression 1.8.2. |
| [glob](https://npmscan.com/package/glob), bundled in npm | CVE-2026-118773, moderate; fixed in 14.0.2 | Still present as 13.0.6 in npm 12.2.3. Await a compatible upstream npm release. |
| [minimatch](https://npmscan.com/package/minimatch), bundled in npm | CVE-2026-118764, moderate; fixed in 11.0.1 | Still present as 10.2.5 in npm 12.2.3. Await a compatible upstream npm release. |
| OpenResty | CVE-2026-123007 and the other NGINX 1.31.9 security fixes | Fixed upstream in OpenResty 1.31.9.1; runner image updated to 1.31.9.1-1-bookworm-fat. |
| OpenResty / NGINX | CVE-2026-132779, excessive CPU usage with TLS 1.3 early data | NGINX 1.31.9 remains affected; fixed in NGINX 1.31.10+. NexCore's generated configuration uses HTTP on port 80 and does not enable TLS or ssl_early_data. Custom configurations require review. |

The [OpenResty 1.31.9.1 release](https://openresty.org/en/ann-1031009001.html)
includes NGINX 1.31.9 and its ten upstream security fixes. The
[Docker image release 1.31.9.1-1](https://github.com/openresty/docker-openresty/blob/master/CHANGELOG.md)
publishes all supported flavors. The exact bookworm-fat tag was verified in the
registry for amd64 and arm64. The
[NGINX advisories](https://nginx.org/en/security_advisories.html) also list the
newer TLS early-data issue above; this update is not a claim that every possible
custom NGINX configuration is free of known vulnerabilities.

Dependabot is configured to check Docker image updates daily after the config
reaches the default branch. It proposes pull requests for review; it does not
automatically merge, deploy, or verify CVE fixes. npm, serve, pnpm, and Corepack
pins in Dockerfile commands still require manual review.

## Audit scope and limits

NPMScan checked the four original tool pins and the exact 229 package/version
pairs in an isolated install of the updated npm, serve, pnpm, and Corepack tools.
The exact inventory scan supersedes an earlier depth-limited graph scan. Two
remaining advisories affect npm's bundled dependencies; npm audit reports 19
affected dependency entries from those two root advisories, with no high or
critical entries. Replacing those packages with incompatible major versions
inside npm's published bundle is deferred to upstream.

No maintainer or publish-provenance anomalies were found for compression 1.8.2.
[Yarn Classic](https://npmscan.com/package/yarn) remains at 1.22.22 for existing
lockfile compatibility. It has an install script and a stale-release signal;
no known advisory was returned for that version. A migration to modern Yarn
requires separate compatibility work.

This is not a clean container-scan claim: OS packages and OpenResty's bundled
libraries require scanning the rebuilt images, and deployed applications have
separate dependency trees. Embedded dependencies in bundled single-file tools
are not fully enumerated by an npm package.json inventory.

Baseline validation (2026-11-19): all 17 CLI tests passed on Node 24.22.3. The updated serve passed
HTTP and gzip smoke checks, and Corepack prepared both pinned package managers.
Manifest consistency and Dockerfile RUN shell syntax checks passed. Full image
builds and container scans were unverified because the local Docker daemon
was not running at that time.

OpenResty validation (2026-12-02): the updated runner built successfully on
linux/arm64 using `--pull --no-cache`. All 17 CLI tests passed. A temporary
container passed `openresty -t`, static HTTP responses, and upstream proxy
responses with the Lua body filter enabled for all nine framework presets.
These checks use a minimal test upstream, not full framework application builds.
The master runtime was unchanged and was not rebuilt in this follow-up. A full
container vulnerability scan and a fresh npm advisory scan remain outstanding.
