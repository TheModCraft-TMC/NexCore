# Security update: 0.9.1

> **Historical.** These pins were superseded in 0.10.0 when this work was merged
> with v0.9.2 (Node 24.22.3 LTS, OpenResty 1.31.9.1-1, npm 12.2.3, serve 14.2.8;
> npm's bundled undici/ip-address are now patched upstream). See
> [docs/dependency-security.md](docs/dependency-security.md) for the current state.

Checked on 2026-10-26. Docker Compose files were left unchanged.

Published runner tags: `themodcrafttmc/nexcore:0.9.1` and
`themodcrafttmc/nexcore:latest`, both containing `linux/amd64` and `linux/arm64`.
Both tags resolve to manifest digest
`sha256:718927be8ec0da64673dc5776b1967d096708e7acda6a133f28cac7e8ab7fc58`.
The master target was built and validated locally.

## Updated versions

| Component | Version |
| --- | --- |
| Node | 26.12.1 Current, digest-pinned in Dockerfile |
| OpenResty base image | 1.31.1.1-5-bookworm-fat, digest-pinned |
| npm | 12.2.1 |
| Corepack | 0.36.0 |
| pnpm | 12.15.0 |
| Yarn Classic | 1.22.22, latest Classic release |
| serve | 14.2.6, latest release |

Debian packages are upgraded during image builds. The CLI and all nine preset
manifests now select npm 12.2.1. The CLI requires at least Node 24.22.1.

## Dependency fixes

| Dependency | Fixed version | Findings |
| --- | --- | --- |
| [compression](https://npmscan.com/package/compression) | 1.8.2 | CVE-2026-87776, high severity response-close memory leak |
| [undici](https://npmscan.com/package/undici) | 6.29.1 | CVE-2026-109924 and CVE-2026-109869, moderate/high severity denial of service |
| [ip-address](https://npmscan.com/package/ip-address) | 10.7.4 | CVE-2026-111997, moderate severity quadratic parsing |

The runtime-tools lockfile overrides serve's pinned compression version.
npm bundles vulnerable copies of undici and ip-address even in its latest
release. The runner replaces those copies with symlinks to the locked patched
packages. Ordinary npm overrides do not replace bundled copies. Future npm
upgrades must recheck these patches and their compatibility.

The master image removes unused package managers. Yarn Classic has an install
script and a stale release cadence; it is retained for existing lockfile
compatibility. The image prepares it through Corepack.

## Validation

- All 17 CLI tests passed inside the final runner on AMD64 and ARM64.
- All three master integration tests passed inside the final master on ARM64.
- The final runner's 233 npm package versions had zero known vulnerabilities
  in the NPMScan/OSV inventory check.
- npm's registry query works with the patched bundled libraries.
- The patched serve passes an HTTP request test; OpenResty configuration validates.
- Docker Scout on each runner architecture reported 181 Debian findings: 10 high,
  8 medium, 152 low, and 11 unspecified. None had an available fixed version
  in the selected Bookworm packages. No non-Debian findings were reported.
- The ARM64 master scan reported 50 Debian findings, also without available
  fixes in the selected packages.

These images are not vulnerability-free. Applications cloned by NexCore keep
their own dependencies and require separate updates. Base-image digests must
be updated explicitly when selecting newer images.
