# Build-once deployment (0.10)

```text
GitHub push
  → POST /webhooks/github on the Go master
  → verify HMAC-SHA256 signature + delivery ID
  → queue a build for the matching BUILD_TARGET (parallel across targets,
    collapsed per target)
  → git fetch → bun install → bun run build → drop dev dependencies
  → pack runtime output → Ed25519-sign manifest → store in the package registry
  → release event to replicas (SSE)
  → replica: verify signature, target, platform, ABI, order → download →
    verify SHA-256 → unpack safely → start on alternate port → reload OpenResty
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
