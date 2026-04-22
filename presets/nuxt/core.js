export const sync = {
    paths() {
        return [
            { src: ".output/public", dest: "." },
        ];
    },
};

export const server = {
    cmd(_root, port) {
        return { cmd: "node", args: [".output/server/index.mjs"], env: { PORT: String(port), HOST: "127.0.0.1" } };
    },
    readyString: "listening",
};

export const cache = {
    "/_nuxt/": {
        control: "public, max-age=31536000, immutable",
        nginxBlock: "static_assets",
    },
    "/": {
        control: "public, max-age=0, must-revalidate",
        etag: true,
        nginxBlock: "html_pages",
    },
    "@ssr": {
        control: "public, max-age=0, must-revalidate",
        diskCache: true,
        nginxBlock: "ssr_proxy",
    },
};

export const routes = {
    strategy: "static-first",
    types: {
        static: { match: "try_files", fallback: "ssr" },
        ssr:    { match: "proxy", diskCache: true, cacheKey: "$uri", fallback: null },
        api:    { match: "prefix", prefix: "/api/", proxy: true, diskCache: false, control: "no-store" },
    },
};