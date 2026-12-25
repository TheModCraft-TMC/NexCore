# Build-once deployment (0.10)

```text
GitHub push
  → POST /webhooks/github on the Go master
  → verify HMAC-SHA256 signature + delivery ID
  → BUILD_TARGET? resolve the branch head and fetch the source tarball (GitHub API)
  → detect the framework (nothing is executed) and split into jobs:
      static site / Java → one "any" job; Go → one job per platform (cross);
      Node server / Rust → one job per platform on a builder of that platform
  → builders long-poll POST /builders/claim (BUILDER_TOKEN), get a one-time
    job token, download the source, build, upload the package
  → all jobs done → sign one manifest with every platform's package → store
  → release event to replicas (SSE)
  → replica: verify signature, target, platform, ABI, order → download its
    platform's package → verify SHA-256 → unpack safely → start on the
    alternate port → reload OpenResty
```

# Deployment control plane

```text
GitHub push
  → POST /webhooks/github
  → verify HMAC-SHA256 signature + delivery ID
  → match repository and branch
  → publish deploy event to authenticated SSE subscribers
  → local runner pulls, builds, and restarts its framework/OpenResty processes
```

# Request path on each runner

```text
Request → OpenResty
1. try_files $uri $uri/index.html   → hit? serve static ✓
2. try_files /__ssr_cache__$uri     → hit? serve cached SSR ✓
3. proxy_pass → framework server
   └─ Lua body filter writes the response to /__ssr_cache__/$uri/index.html
4. Rebuild clears OUTPUT_DIR/__ssr_cache__ and fully busts the SSR cache
```
