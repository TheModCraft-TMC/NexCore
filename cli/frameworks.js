import { REPO_PATH } from "./config.js";
import { c } from "./ui.js";
import { exists, readRaw } from "./shell.js";

// ─── Framework Registry ───────────────────────────────────────────────────────
// Order matters: frameworks with unique config files first, then those sharing
// vite.config.ts (Remix before Vue) to avoid false positives.
//
// Each framework defines:
//   outputPath  — full build output dir (used by the framework server)
//   staticPath  — subdirectory containing pre-rendered / static files for NGINX
//   serverCmd   — how to start the framework's own server (SSR / dynamic)
export const FRAMEWORKS = [
    {
        id: "nextjs", name: "Next.js", icon: "▲", color: c.bWhite, preset: "nextjs",
        configs: ["next.config.js","next.config.mjs","next.config.ts"],
        outputPath(root) {
            const raw = readRaw(`${root}/next.config.js`) || readRaw(`${root}/next.config.mjs`) || readRaw(`${root}/next.config.ts`);
            return raw.includes("standalone") ? ".next/standalone" : "dist";
        },
        staticPath(root) {
            const raw = readRaw(`${root}/next.config.js`) || readRaw(`${root}/next.config.mjs`) || readRaw(`${root}/next.config.ts`);
            if (raw.includes("standalone")) {
                // standalone builds: static assets live in .next/static, public files in public/
                // copy both — NGINX serves them, Node handles SSR routes
                return [".next/standalone/public", ".next/static"];
            }
            return "dist";
        },
        staticPrefix: "/_next/",
        serverCmd(root, port) {
            const raw = readRaw(`${root}/next.config.js`) || readRaw(`${root}/next.config.mjs`) || "";
            return raw.includes("standalone")
                ? { cmd:"node", args:[".next/standalone/server.js"],   env:{ PORT:String(port) } }
                : { cmd:"npx",  args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "ready",
    },
    {
        id: "nuxt", name: "Nuxt", icon: "💚", color: c.bGreen, preset: "nuxt",
        configs: ["nuxt.config.js","nuxt.config.ts"],
        outputPath() { return ".output"; },
        staticPath() { return ".output/public"; },
        staticPrefix: "/_nuxt/",
        serverCmd(_root, port) {
            return { cmd:"node", args:[".output/server/index.mjs"], env:{ PORT:String(port), HOST:"127.0.0.1" } };
        },
        serverReady: "Listening",
    },
    {
        id: "angular", name: "Angular", icon: "🅰", color: c.bRed, preset: "angular",
        configs: ["angular.json"],
        outputPath(root) {
            try {
                const angular = JSON.parse(readRaw(`${root}/angular.json`));
                const project = Object.keys(angular.projects || {})[0];
                if (project) {
                    const outDir = angular.projects[project]?.architect?.build?.options?.outputPath;
                    if (outDir) return outDir;
                }
            } catch {}
            return "dist";
        },
        staticPath(root) {
            // Angular SSR: browser/ has pre-rendered content, server/ has SSR
            const base = FRAMEWORKS[2].outputPath(root);
            return exists(`${root}/${base}/browser`) ? `${base}/browser` : base;
        },
        staticPrefix: null,
        serverCmd(root, port) {
            return exists(`${root}/dist/server/server.mjs`)
                ? { cmd:"node", args:["dist/server/server.mjs"], env:{ PORT:String(port) } }
                : { cmd:"npx",  args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "listening",
    },
    {
        id: "astro", name: "Astro", icon: "✦", color: c.bMagenta, preset: "astro",
        configs: ["astro.config.mjs","astro.config.js","astro.config.ts"],
        outputPath() { return "dist"; },
        staticPath(root) {
            // Astro SSR: client/ has static assets, otherwise dist/ is fully static
            return exists(`${root}/dist/client`) ? "dist/client" : "dist";
        },
        staticPrefix: "/_astro/",
        serverCmd(_root, port) {
            return exists(`${REPO_PATH}/dist/server/entry.mjs`)
                ? { cmd:"node", args:["./dist/server/entry.mjs"], env:{ PORT:String(port), HOST:"127.0.0.1" } }
                : { cmd:"npx",  args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "listening",
    },
    {
        id: "sveltekit", name: "SvelteKit", icon: "◆", color: c.bRed, preset: "sveltekit",
        configs: ["svelte.config.js","svelte.config.ts"],
        outputPath(root) {
            const raw = readRaw(`${root}/svelte.config.js`) || readRaw(`${root}/svelte.config.ts`);
            return raw.includes("adapter-node") ? "build" : "dist";
        },
        staticPath(root) {
            const raw = readRaw(`${root}/svelte.config.js`) || readRaw(`${root}/svelte.config.ts`);
            // adapter-node: build/client has static, build/server has SSR
            if (raw.includes("adapter-node")) return "build/client";
            return "dist";
        },
        staticPrefix: "/_app/",
        serverCmd(root, port) {
            const raw = readRaw(`${root}/svelte.config.js`) || readRaw(`${root}/svelte.config.ts`);
            return raw.includes("adapter-node")
                ? { cmd:"node", args:["build/index.js"], env:{ PORT:String(port), HOST:"127.0.0.1" } }
                : { cmd:"npx",  args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "listening",
    },
    {
        id: "gatsby", name: "Gatsby", icon: "⬡", color: c.bMagenta, preset: "gatsby",
        configs: ["gatsby-config.js","gatsby-config.ts","gatsby-config.mjs"],
        outputPath() { return "public"; },
        staticPath() { return "public"; },
        staticPrefix: null,
        serverCmd(_root, port) {
            return { cmd:"npx", args:["serve","public","-l",String(port)], env:{} };
        },
        serverReady: "Accepting connections",
    },
    {
        id: "solidstart", name: "SolidStart", icon: "◇", color: c.bBlue, preset: "solidstart",
        configs: ["app.config.js","app.config.ts"],
        outputPath() { return ".output"; },
        staticPath() {
            return exists(`${REPO_PATH}/.output/public`) ? ".output/public" : ".output";
        },
        staticPrefix: "/assets/",
        serverCmd(_root, port) {
            return exists(`${REPO_PATH}/.output/server/index.mjs`)
                ? { cmd:"node", args:[".output/server/index.mjs"], env:{ PORT:String(port), HOST:"127.0.0.1" } }
                : { cmd:"npx", args:["serve",".output/public","-l",String(port)], env:{} };
        },
        serverReady: "listening",
    },
    {
        id: "remix", name: "Remix", icon: "💿", color: c.bCyan, preset: "remix",
        configs: ["remix.config.js","remix.config.ts","vite.config.ts"],
        outputPath() { return "build"; },
        staticPath() { return "build/client"; },
        staticPrefix: "/assets/",
        serverCmd(_root, port) {
            return exists(`${REPO_PATH}/build/server/index.js`)
                ? { cmd:"npx", args:["remix-serve","build/server/index.js"], env:{ PORT:String(port) } }
                : { cmd:"npx", args:["serve","build/client","-l",String(port)], env:{} };
        },
        serverReady: "started",
        detect(root) {
            return exists(`${root}/remix.config.js`) || exists(`${root}/remix.config.ts`) ||
                (exists(`${root}/vite.config.ts`) && readRaw(`${root}/vite.config.ts`).includes("remix"));
        },
    },
    {
        id: "vue", name: "Vue / Vite", icon: "⚡", color: c.bYellow, preset: "vue",
        configs: ["vite.config.js","vite.config.ts"],
        outputPath() { return "dist"; },
        staticPath() { return "dist"; },
        staticPrefix: "/assets/",
        serverCmd(_root, port) {
            return { cmd:"npx", args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "Accepting connections",
    },
];

export function detectFramework() {
    for (const fw of FRAMEWORKS) {
        if (fw.detect) {
            if (fw.detect(REPO_PATH)) return fw;
        } else if (fw.configs.some(f => exists(`${REPO_PATH}/${f}`))) {
            return fw;
        }
    }
    return null;
}
