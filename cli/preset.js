import fs from "fs";
import * as path from "node:path";
import { REPO_PATH, PRESETS_DIR, PUSH_TURBO_CONFIG, COMMIT_TURBO_CHANGES, GITHUB_BRANCH, DEBUG } from "./config.js";
import { c, section, log, spinner, warn } from "./ui.js";
import { readRaw, loadJSON, saveJSON } from "./shell.js";
import { runGit } from "./git.js";

// ─── Config Merging ──────────────────────────────────────────────────────────
export function mergeConfigFile(presetFile, repoFile) {
    if (!fs.existsSync(repoFile)) {
        fs.copyFileSync(presetFile, repoFile);
        log(`${c.bGreen}↻${c.reset}  ${path.basename(repoFile)} created from preset`);
        return true;
    }

    const fileName = path.basename(repoFile);
    let content = fs.readFileSync(repoFile, 'utf-8');
    const original = content;

    // Only Next.js needs legacy output overrides. Other supported frameworks
    // already build into the paths consumed by their runtime adapters.
    const insertions = fileName.includes("next.config")
        ? { distDir: "dist", output: "standalone" }
        : {};

    for (const [key, value] of Object.entries(insertions)) {
        const valStr = typeof value === "string" ? `"${value}"` : value;
        const keyRegex = new RegExp(`\\b${key}\\s*:\\s*(['"\`])([^'"\`]*)\\1`);
        const existing = content.match(keyRegex);

        if (existing) {
            if (existing[2] !== value) {
                content = content.replace(keyRegex, `${key}: ${valStr}`);
            }
        } else if (new RegExp(`\\b${key}\\s*:`).test(content)) {
            // Do not overwrite expressions or other syntax we cannot compare
            // safely, and never insert a duplicate property.
            continue;
        } else {
            const configStart = content.match(/(const\s+\w+\s*=\s*\{|export\s+default\s*\{|module\.exports\s*=\s*\{)/);
            if (configStart) {
                const index = configStart.index + configStart[0].length;
                content = content.slice(0, index) + `\n    ${key}: ${valStr},` + content.slice(index);
            }
        }
    }

    if (content !== original) {
        fs.writeFileSync(repoFile, content);
        log(`${c.bGreen}↻${c.reset}  ${fileName} ${c.gray}patched successfully${c.reset}`);
        return true;
    }
    return false;
}

// ─── Preset Sync ──────────────────────────────────────────────────────────────
export function pushPreset(fw) {
    if (!PUSH_TURBO_CONFIG) return;
    const presetDir = `${PRESETS_DIR}/${fw.preset ?? fw.id}`;
    if (!fs.existsSync(presetDir)) { warn(`Preset dir not found: ${presetDir}`); return; }

    section("⬡", "Preset Sync", c.bBlue);
    let changed = false;

    const internalFiles = ["nginx.conf", "core.js"];
    
    for (const internal of internalFiles) {
        const internalPath = path.join(REPO_PATH, internal);
        if (fs.existsSync(internalPath)) {
            fs.unlinkSync(internalPath);
            log(`${c.red}✖${c.reset}  ${internal} ${c.gray}removed from repo (internal only)${c.reset}`);
            changed = true;
        }
    }

    for (const file of fs.readdirSync(presetDir)) {
        if (internalFiles.includes(file)) continue;

        const src  = path.join(presetDir, file);
        const dest = path.join(REPO_PATH, file);

        if (file === "turborepo.json") {
            const turboPath = path.join(REPO_PATH, "turbo.json");
            if (!fs.existsSync(turboPath)) {
                log(`${c.bGreen}✓${c.reset}  turbo.json  ${c.gray}not used by project${c.reset}`);
                continue;
            }
            const presetCfg = loadJSON(src);
            const repoCfg   = loadJSON(turboPath);
            const merged    = {
                ...presetCfg,
                ...repoCfg,
                tasks: { ...presetCfg.tasks, ...repoCfg.tasks },
            };
            if (JSON.stringify(repoCfg) !== JSON.stringify(merged)) {
                saveJSON(turboPath, merged);
                log(`${c.bYellow}↻${c.reset}  turborepo.json → turbo.json`);
                changed = true;
            } else {
                log(`${c.bGreen}✓${c.reset}  turbo.json  ${c.gray}unchanged${c.reset}`);
            }
            continue;
        }

        if (file === "package.json") {
            // Runtime selection is lockfile-based and the normal build script is
            // used, so mutating packageManager/type/scripts is unnecessary.
            log(`${c.bGreen}✓${c.reset}  package.json  ${c.gray}left untouched${c.reset}`);
            continue;
        }

        if (fw.configs.includes(file) || file.includes("vite.config")) {
            if (mergeConfigFile(src, dest)) changed = true;
            continue;
        }

        const srcContent  = readRaw(src);
        const destContent = fs.existsSync(dest) ? readRaw(dest) : null;
        if (srcContent !== destContent) {
            fs.copyFileSync(src, dest);
            log(`${c.bYellow}↻${c.reset}  ${file}  ${c.dim}synced from preset${c.reset}`);
            changed = true;
        } else {
            log(`${c.bGreen}✓${c.reset}  ${file}  ${c.gray}unchanged${c.reset}`);
        }
    }

    if (!changed || !COMMIT_TURBO_CHANGES) return;

    const s = spinner("Committing preset changes");
    try {
        runGit(["config", "user.email", "container@deployment.local"]);
        runGit(["config", "user.name", "Deployment Container"]);
        runGit(["add", "-A"]);
        runGit(["commit", "-m", `chore: sync ${fw.id} preset [skip ci] [skip nexcore]`]);
        runGit(["push", "origin", GITHUB_BRANCH], REPO_PATH, { authenticated: true });
        s.stop(true, "Preset committed and pushed");
    } catch(e) { s.stop(false, `Commit failed — ${DEBUG?e.message:""}`); }
}
