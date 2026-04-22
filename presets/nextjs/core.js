import { exists } from "../../cli/shell.js";

export const sync = {
    // Called after build — returns list of { src, dest } to copy into OUTPUT_DIR
    // dest is relative to OUTPUT_DIR, "." means root
    paths(root) {
        // If standalone exists, it's the source for everything
        if (exists(`${root}/dist/standalone`)) {
            return [
                { src: "dist/standalone/.next/static", dest: "_next/static" },
                { src: "dist/standalone/public",       dest: "." },
                // Also copy the general static folder if it's there
                { src: "dist/static",                  dest: "_next/static" },
            ];
        }
        // Standard build
        return [
            { src: "dist/server/pages", dest: ".",           map: "htmlPages" },
            { src: "dist/static",       dest: "_next/static"                  },
        ];
    },
};

export const server = {
    cmd(root, port) {
        if (exists(`${root}/dist/standalone`)) {
            return { cmd: "node", args: ["dist/standalone/server.js"], env: { PORT: String(port) } };
        }
        return { cmd: "npx", args: ["next", "start", "-p", String(port)], env: {} };
    },
    readyString: "ready",
};

export const cache = {
    "/_next/static/": {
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
        static: {
            match: "try_files",         // $uri $uri/index.html
            fallback: "ssr",
        },
        // Rendered on first request, written to disk, served statically after
        ssr: {
            match: "proxy",
            diskCache: true,            // write response to OUTPUT_DIR on first hit
            cacheKey: "$uri",
            fallback: null,
        },
        api: {
            match: "prefix",
            prefix: "/api/",
            proxy: true,
            diskCache: false,
            control: "no-store",
        },
    },
};
