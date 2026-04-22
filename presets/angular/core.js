export const sync    = { paths: () => [{ src: "dist/browser", dest: "." }] };
export const server  = { cmd: (_,p) => ({ cmd:"node", args:["dist/server/server.mjs"], env:{ PORT:String(p) } }), readyString: "listening" };
export const cache   = { "/": { control:"public, max-age=0, must-revalidate", etag:true, nginxBlock:"html_pages" }, "@ssr": { diskCache:true, nginxBlock:"ssr_proxy" } };
export const routes  = { strategy:"static-first", types:{ static:{ match:"try_files", fallback:"ssr" }, ssr:{ match:"proxy", diskCache:true, cacheKey:"$uri", fallback:null } } };