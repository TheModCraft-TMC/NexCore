export const sync = {
    paths() {
        return [{ src: "dist", dest: "." }];
    },
};

export const server = {
    cmd(_root, port) {
        return { cmd: "npx", args: ["serve", "dist", "-l", String(port)], env: {} };
    },
    readyString: "accepting connections",
};

export const cache = {
    "/_astro/": {
        control: "public, max-age=31536000, immutable",
        nginxBlock: "static_assets",
    },
    "/": {
        control: "public, max-age=0, must-revalidate",
        etag: true,
        nginxBlock: "html_pages",
    },
};

export const routes = {
    strategy: "static-first",
    types: {
        static: { match: "try_files", fallback: "framework" },
    },
};