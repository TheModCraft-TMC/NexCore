import { exists } from "../../cli/shell.js";
import fs from "node:fs";

function isNextBuild(root, directory) {
    return exists(`${root}/${directory}/BUILD_ID`)
        || exists(`${root}/${directory}/required-server-files.json`)
        || exists(`${root}/${directory}/standalone/server.js`);
}

export function detectNextBuildDir(root) {
    for (const directory of [".next", "dist"]) {
        if (isNextBuild(root, directory)) return directory;
    }
    for (const entry of fs.readdirSync(root, { withFileTypes: true })) {
        if (entry.isDirectory() && isNextBuild(root, entry.name)) return entry.name;
    }
    return ".next";
}

export const sync = {
    // Called after build — returns list of { src, dest } to copy into OUTPUT_DIR
    // dest is relative to OUTPUT_DIR, "." means root
    paths(root) {
        const buildDir = detectNextBuildDir(root);
        return [
            { src: "public",             dest: "." },
            { src: `${buildDir}/static`,  dest: "_next/static" },
        ];
    },
};

export const server = {
    cmd(root, port) {
        const buildDir = detectNextBuildDir(root);
        const standalone = exists(`${root}/${buildDir}/standalone/server.js`)
            ? `${buildDir}/standalone/server.js`
            : "";
        if (standalone) {
            return { cmd: "node", args: [standalone], env: { PORT: String(port) } };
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
