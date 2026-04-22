export const sync = {paths: () => [{src: "build/client", dest: "."}]};
export const server = {
    cmd: (_, p) => ({
        cmd: "npx", args: ["remix-serve", "build/server/index.js"], env: {PORT: String(p)}
    }), readyString: "started"
};
export const cache = {
    "/assets/": {control: "public, max-age=31536000, immutable", nginxBlock: "static_assets"},
    "/": {control: "public, max-age=0, must-revalidate", etag: true, nginxBlock: "html_pages"},
    "@ssr": {diskCache: true, nginxBlock: "ssr_proxy"}
};
export const routes = {
    strategy: "static-first", types: {
        static: {match: "try_files", fallback: "ssr"},
        ssr: {match: "proxy", diskCache: true, cacheKey: "$uri", fallback: null},
        api: {match: "prefix", prefix: "/api/", proxy: true, diskCache: false, control: "no-store"}
    }
};