Request → NGINX
1. try_files $uri $uri/index.html   → hit? serve static ✓
2. try_files /__ssr_cache__$uri     → hit? serve cached SSR ✓
3. proxy_pass → framework server
   └─ lua/after response: write body to /__ssr_cache__/$uri/index.html
4. On rebuild: rm -rf OUTPUT_DIR/__ssr_cache__/*  → cache fully busted ✓