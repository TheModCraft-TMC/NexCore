import path from "path";
import { REPO_PATH, PRESETS_DIR } from "./config.js";
import { exists, readRaw } from "./shell.js";

// ─── Core Loader ──────────────────────────────────────────────────────────────
// Dynamically imports presets/[id]/core.js which owns:
//   sync   — what to copy where after build
//   server — how to start the framework server
//   cache  — NGINX cache rules per path type
//   routes — per-route-type proxy/static strategy
async function loadCore(id) {
    try {
        return await import(`${PRESETS_DIR}/${id}/core.js`);
    } catch {
        return null;
    }
}

// ─── Framework Registry ───────────────────────────────────────────────────────
// Detection logic stays here — it needs access to the repo filesystem.
// Everything else (paths, server cmd, cache rules) lives in core.js.
//
// Order matters: more specific configs first to avoid false positives
// (Remix before Vue since both may have vite.config.ts).
export const FRAMEWORKS = [
    {
        id: "nextjs", name: "Next.js", icon: "▲",
        configs: ["next.config.js", "next.config.mjs", "next.config.ts"],
    },
    {
        id: "nuxt", name: "Nuxt", icon: "💚",
        configs: ["nuxt.config.js", "nuxt.config.ts"],
    },
    {
        id: "angular", name: "Angular", icon: "🅰",
        configs: ["angular.json"],
    },
    {
        id: "astro", name: "Astro", icon: "✦",
        configs: ["astro.config.mjs", "astro.config.js", "astro.config.ts"],
    },
    {
        id: "sveltekit", name: "SvelteKit", icon: "◆",
        configs: ["svelte.config.js", "svelte.config.ts"],
    },
    {
        id: "gatsby", name: "Gatsby", icon: "⬡",
        configs: ["gatsby-config.js", "gatsby-config.ts", "gatsby-config.mjs"],
    },
    {
        id: "solidstart", name: "SolidStart", icon: "◇",
        configs: ["app.config.js", "app.config.ts"],
    },
    {
        id: "remix", name: "Remix", icon: "💿",
        // Remix can share vite.config.ts with Vue — use content check
        detect(root) {
            return exists(`${root}/remix.config.js`)
                || exists(`${root}/remix.config.ts`)
                || (exists(`${root}/vite.config.ts`) && readRaw(`${root}/vite.config.ts`).includes("remix"));
        },
    },
    {
        id: "vue", name: "Vue / Vite", icon: "⚡",
        configs: ["vite.config.js", "vite.config.ts"],
    },
];

// ─── Detection ────────────────────────────────────────────────────────────────
export function detectFramework() {
    for (const fw of FRAMEWORKS) {
        const detected = fw.detect
            ? fw.detect(REPO_PATH)
            : fw.configs.some(f => exists(`${REPO_PATH}/${f}`));
        if (detected) return fw;
    }
    return null;
}

// ─── Core Resolver ────────────────────────────────────────────────────────────
// Attaches the loaded core.js exports onto the framework object.
// Returns null if no core.js found for this framework.
export async function resolveFramework(fw) {
    const core = await loadCore(fw.id);
    if (!core) return null;
    return { ...fw, core };
}
