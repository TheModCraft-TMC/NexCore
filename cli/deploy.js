import path from "path";
import { execSync } from "child_process";
import { REPO_PATH, OUTPUT_DIR, GITHUB_BRANCH, DEBUG, state } from "./config.js";
import { c, section, log, spinner, fail, elapsed, debug } from "./ui.js";
import { run, runLoud, runSilent, exists } from "./shell.js";

// ─── Repository ───────────────────────────────────────────────────────────────
export function cloneOrPull() {
    const { GITHUB_URL, GITHUB_TOKEN } = process.env;
    if (!GITHUB_URL || !GITHUB_TOKEN) fail("GITHUB_URL and GITHUB_TOKEN are required");
    const url = `https://oauth2:${GITHUB_TOKEN}@${GITHUB_URL.replace("https://", "")}`;

    section("⎇", "Repository");
    if (!exists(REPO_PATH)) {
        const s = spinner(`Cloning  ${c.dim}${GITHUB_URL}${c.reset}`);
        try { run(`git clone --branch ${GITHUB_BRANCH} ${url} ${REPO_PATH}`, "/app"); s.stop(true, `Cloned → ${REPO_PATH}`); }
        catch(e) { s.stop(false, "Clone failed"); fail(e.message); }
    } else {
        const s = spinner("Pulling latest");
        try {
            run("git fetch --all"); run(`git reset --hard origin/${GITHUB_BRANCH}`); run("git clean -fd");
            const hash = runSilent("git rev-parse --short HEAD");
            const msg  = runSilent("git log -1 --pretty=%s").slice(0, 55);
            s.stop(true, `${c.yellow}${hash}${c.reset}  ${c.dim}${msg}${c.reset}`);
        } catch(e) { s.stop(false, "Pull failed"); fail(e.message); }
    }
}

// ─── Dependencies ─────────────────────────────────────────────────────────────
export function installDeps(pm) {
    section("◈", "Dependencies");
    const cmds = { pnpm: "pnpm install --frozen-lockfile", yarn: "yarn install --frozen-lockfile", npm: "npm install --legacy-peer-deps" };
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
// Maps framework page output to NGINX-friendly structure:
//   foo.html  →  foo/index.html   (so NGINX try_files $uri/index.html works)
//   index.html stays as index.html
function syncHtmlPages(src, dest) {
    const files = execSync(`find ${src} -name "*.html"`, { cwd: "/" })
        .toString().trim().split("\n").filter(Boolean);

    for (const file of files) {
        const rel    = file.replace(src + "/", "");           // e.g. home.html | nested/page.html
        const route  = rel.replace(/\.html$/, "");            // e.g. home      | nested/page
        const target = route === "index"
            ? path.join(dest, "index.html")
            : path.join(dest, route, "index.html");

        execSync(`mkdir -p ${path.dirname(target)}`, { cwd: "/" });
        execSync(`cp ${file} ${target}`, { cwd: "/" });
        debug(`  mapped ${rel} → ${target.replace(dest, "")}`);
    }
}

// ─── Static Output Sync ───────────────────────────────────────────────────────
// Reads sync.paths() from the framework's core.js.
// Each entry: { src: "relative/to/repo", dest: "relative/to/OUTPUT_DIR", map?: "htmlPages" }
//
// Busts SSR disk cache on every rebuild — it lives in OUTPUT_DIR/__ssr_cache__
// and gets wiped here so stale SSR pages don't survive a new deploy.
export function copyStaticOutput(fw) {
    section("⇲", "Static Sync");
    const s = spinner("Syncing static output");

    try {
        // Wipe everything including previous SSR cache
        run(`rm -rf ${OUTPUT_DIR}/* || true`, "/");
        run(`mkdir -p ${OUTPUT_DIR}`, "/");

        const entries = fw.core.sync.paths(REPO_PATH);

        for (const { src, dest, map } of entries) {
            const fullSrc  = path.join(REPO_PATH, src);
            const fullDest = dest === "." ? OUTPUT_DIR : path.join(OUTPUT_DIR, dest);

            if (!exists(fullSrc)) {
                debug(`Static path not found, skipping: ${fullSrc}`);
                continue;
            }

            run(`mkdir -p ${fullDest}`, "/");

            if (map === "htmlPages") {
                // Remap foo.html → foo/index.html for NGINX try_files
                syncHtmlPages(fullSrc, fullDest);
            } else {
                run(`cp -r ${fullSrc}/. ${fullDest}/`, "/");
            }
        }

        // Pre-create SSR cache dir so NGINX can serve from it immediately
        run(`mkdir -p ${OUTPUT_DIR}/__ssr_cache__`, "/");

        s.stop(true, `Static files → ${c.bCyan}${OUTPUT_DIR}${c.reset}`);
    } catch(e) {
        s.stop(false, "Copy failed");
        fail(e.message);
    }
}
