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
