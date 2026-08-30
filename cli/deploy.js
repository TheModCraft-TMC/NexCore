import path from "path";
import fs from "node:fs";
import { REPO_PATH, OUTPUT_DIR, GITHUB_BRANCH, DEBUG, state } from "./config.js";
import { c, section, log, spinner, fail, elapsed, debug } from "./ui.js";
import { run, runLoud, exists } from "./shell.js";
import { githubHttpsUrl, runGit, runGitSilent } from "./git.js";

// ─── Repository ───────────────────────────────────────────────────────────────
export function cloneOrPull() {
    const { GITHUB_URL, GITHUB_TOKEN } = process.env;
    if (!GITHUB_URL || !GITHUB_TOKEN) fail("GITHUB_URL and GITHUB_TOKEN are required");
    let url;
    try { url = githubHttpsUrl(GITHUB_URL); }
    catch (error) { fail(error.message); }

    section("⎇", "Repository");
    if (!exists(REPO_PATH)) {
        const s = spinner(`Cloning  ${c.dim}${GITHUB_URL}${c.reset}`);
        try {
            runGit(["clone", "--branch", GITHUB_BRANCH, "--single-branch", url, REPO_PATH], "/app", { authenticated: true });
            s.stop(true, `Cloned → ${REPO_PATH}`);
        }
        catch(e) { s.stop(false, "Clone failed"); fail(e.message); }
    } else {
        const s = spinner("Pulling latest");
        try {
            // Migrate repositories cloned by older NexCore versions away from
            // credential-bearing origin URLs before any network operation.
            runGit(["remote", "set-url", "origin", url]);
            runGit(["fetch", "--all", "--prune"], REPO_PATH, { authenticated: true });
            runGit(["reset", "--hard", `origin/${GITHUB_BRANCH}`]);
            runGit(["clean", "-fd"]);
            const hash = runGitSilent(["rev-parse", "--short", "HEAD"]);
            const msg  = runGitSilent(["log", "-1", "--pretty=%s"]).slice(0, 55);
            s.stop(true, `${c.yellow}${hash}${c.reset}  ${c.dim}${msg}${c.reset}`);
        } catch(e) { s.stop(false, "Pull failed"); fail(e.message); }
    }
}

// ─── Dependencies ─────────────────────────────────────────────────────────────
export function installDeps(pm) {
    section("◈", "Dependencies");
    const hasNpmLock = exists(`${REPO_PATH}/package-lock.json`) || exists(`${REPO_PATH}/npm-shrinkwrap.json`);
    const cmds = {
        pnpm: "pnpm install --frozen-lockfile",
        yarn: "yarn install --frozen-lockfile",
        npm: hasNpmLock
            ? "npm ci --legacy-peer-deps"
            : "npm install --legacy-peer-deps --no-package-lock",
    };
    const s = spinner(`${pm} install`), t = Date.now();
    try { run(cmds[pm]); s.stop(true, `Installed  ${c.gray}${elapsed(t)}${c.reset}`); }
    catch(e) { s.stop(false, "Install failed"); fail(e.message); }
}

// ─── Build ────────────────────────────────────────────────────────────────────
export function build(pm) {
    const hasTurbo = exists(`${REPO_PATH}/turbo.json`);
    const cmds = hasTurbo
        ? { pnpm: "pnpm turbo run build", yarn: "yarn turbo run build", npm: "npx turbo run build" }
        : { pnpm: "pnpm build",           yarn: "yarn build",           npm: "npm run build" };
    log(`${c.gray}cmd${c.reset}  ${c.bWhite}${cmds[pm]}${c.reset}`); console.log();
    const t = Date.now();
    try { runLoud(cmds[pm]); console.log(); log(`${c.bGreen}✓${c.reset}  Build complete  ${c.gray}${elapsed(t)}${c.reset}`); }
    catch(e) { console.log(); fail(`Build failed after ${elapsed(t)}\n\n${e.message}`); }
}

// ─── HTML Page Mapper ─────────────────────────────────────────────────────────
function syncHtmlPages(src, dest) {
    const files = [];
    const visit = directory => {
        for (const entry of fs.readdirSync(directory, { withFileTypes: true })) {
            const file = path.join(directory, entry.name);
            if (entry.isDirectory()) visit(file);
            else if (entry.isFile() && entry.name.endsWith(".html")) files.push(file);
        }
    };
    visit(src);

    for (const file of files) {
        const rel    = path.relative(src, file);
        const route  = rel.replace(/\.html$/, "");
        const target = route === "index"
            ? path.join(dest, "index.html")
            : path.join(dest, route, "index.html");

        fs.mkdirSync(path.dirname(target), { recursive: true });
        fs.copyFileSync(file, target);
        debug(`  mapped ${rel} → ${target.replace(dest, "")}`);
    }
}

export function resetOutputDirectory(directory) {
    const output = path.resolve(directory);
    const unsafe = new Set(["/", "/app", "/app/repo", "/tmp", "/usr", "/usr/share", "/usr/share/nginx", "/var"]);
    if (!path.isAbsolute(directory) || unsafe.has(output)) {
        throw new Error(`Refusing to clear unsafe OUTPUT_DIR: ${directory}`);
    }

    fs.mkdirSync(output, { recursive: true });
    for (const entry of fs.readdirSync(output)) {
        fs.rmSync(path.join(output, entry), { recursive: true, force: true });
    }
    return output;
}

function copyDirectoryContents(src, dest) {
    fs.mkdirSync(dest, { recursive: true });
    for (const entry of fs.readdirSync(src)) {
        fs.cpSync(path.join(src, entry), path.join(dest, entry), { recursive: true, force: true });
    }
}

// ─── Static Output Sync ───────────────────────────────────────────────────────
export function copyStaticOutput(fw) {
    section("⇲", "Static Sync");
    const s = spinner("Syncing static output");

    try {
        const outputDir = resetOutputDirectory(OUTPUT_DIR);

        const entries = fw.core.sync.paths(REPO_PATH);

        for (const { src, dest, map } of entries) {
            const fullSrc  = path.join(REPO_PATH, src);
            const fullDest = dest === "." ? outputDir : path.join(outputDir, dest);

            if (!exists(fullSrc)) {
                debug(`Static path not found, skipping: ${fullSrc}`);
                continue;
            }

            if (map === "htmlPages") {
                syncHtmlPages(fullSrc, fullDest);
            } else {
                copyDirectoryContents(fullSrc, fullDest);
            }
        }

        fs.mkdirSync(path.join(outputDir, "__ssr_cache__"), { recursive: true });

        s.stop(true, `Static files → ${c.bCyan}${OUTPUT_DIR}${c.reset}`);
    } catch(e) {
        s.stop(false, "Copy failed");
        fail(e.message);
    }
}
