import fs from "fs";
import * as path from "node:path";
import { REPO_PATH, PRESETS_DIR, PUSH_TURBO_CONFIG, COMMIT_TURBO_CHANGES, GITHUB_BRANCH, DEBUG } from "./config.js";
import { c, section, log, spinner, warn } from "./ui.js";
import { run, readRaw, loadJSON, saveJSON } from "./shell.js";

// ─── Config Merging ──────────────────────────────────────────────────────────
function mergeConfigFile(presetFile, repoFile) {
    if (!fs.existsSync(repoFile)) {
        fs.copyFileSync(presetFile, repoFile);
        log(`${c.lime}↻${c.reset}  ${path.basename(repoFile)} created from preset`);
        return true;
    }

    const fileName = path.basename(repoFile);
    let content = fs.readFileSync(repoFile, 'utf-8');
    const original = content;

    const insertions = fileName.includes("next.config")
        ? { distDir: "dist", trailingSlash: true }
        : { outDir: "dist" };

    for (const [key, value] of Object.entries(insertions)) {
        const valStr = typeof value === "string" ? `"${value}"` : value;
        const keyRegex = new RegExp(`${key}\\s*:\\s*['"\`][^'"\`]+['"\`]`, "g");

        if (keyRegex.test(content)) {
            content = content.replace(keyRegex, `${key}: ${valStr}`);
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
        log(`${c.lime}↻${c.reset}  ${fileName} ${c.gray}patched successfully${c.reset}`);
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

    // Files that stay inside the deployment container and should NEVER be 
    // pushed to the user's repository.
    const internalFiles = ["nginx.conf", "core.js"];
    
    // Actively remove internal files from the repo directory if they exist
    // to prevent them from being committed by git add -A
    for (const internal of internalFiles) {
        const internalPath = path.join(REPO_PATH, internal);
        if (fs.existsSync(internalPath)) {
            fs.unlinkSync(internalPath);
            log(`${c.red}✖${c.reset}  ${internal} ${c.gray}removed from repo (internal only)${c.reset}`);
            changed = true; // Mark as changed so the deletion is committed
        }
    }

    for (const file of fs.readdirSync(presetDir)) {
        if (internalFiles.includes(file)) continue;

        const src  = path.join(presetDir, file);
        const dest = path.join(REPO_PATH, file);

        if (file === "turborepo.json") {
            const presetCfg = loadJSON(src);
            const turboPath = path.join(REPO_PATH, "turbo.json");
            const repoCfg   = loadJSON(turboPath);
            const merged    = { ...repoCfg, ...presetCfg };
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
            const presetPkg = loadJSON(src);
            const repoPkg   = loadJSON(dest, {});

            const targetPM = "npm@9.8.0";
            const needsPM = repoPkg.packageManager !== targetPM;
            const needsBuildScript = presetPkg.scripts?.["build:nexcore"] && 
                                   repoPkg.scripts?.["build:nexcore"] !== presetPkg.scripts["build:nexcore"];

            if (needsPM || needsBuildScript) {
                const newPkg = { ...repoPkg };
                
                if (needsBuildScript) {
                    newPkg.scripts = { 
                        ...repoPkg.scripts, 
                        "build:nexcore": presetPkg.scripts["build:nexcore"] 
                    };
                }

                const orderedPkg = {};
                delete newPkg.packageManager;
                
                for (const key of Object.keys(newPkg)) {
                    if (key === "scripts") {
                        orderedPkg.packageManager = targetPM;
                    }
                    orderedPkg[key] = newPkg[key];
                }
                
                if (!orderedPkg.packageManager) {
                    orderedPkg.packageManager = targetPM;
                }

                saveJSON(dest, orderedPkg);
                log(`${c.bYellow}↻${c.reset}  package.json  ${c.dim}pm + build:nexcore updated${c.reset}`);
                changed = true;
            } else {
                log(`${c.bGreen}✓${c.reset}  package.json  ${c.gray}unchanged${c.reset}`);
            }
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
        run(`git config user.email "container@deployment.local"`);
        run(`git config user.name "Deployment Container"`);
        run(`git add -A`);
        run(`git commit -m "chore: sync ${fw.id} preset [skip ci]" || true`);
        run(`git push origin ${GITHUB_BRANCH}`);
        s.stop(true, "Preset committed and pushed");
    } catch(e) { s.stop(false, `Commit failed — ${DEBUG?e.message:""}`); }
}
