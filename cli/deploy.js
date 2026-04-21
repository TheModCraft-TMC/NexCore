import { REPO_PATH, OUTPUT_DIR, GITHUB_BRANCH, DEBUG, state } from "./config.js";
import { c, section, log, spinner, fail, elapsed, debug } from "./ui.js";
import { run, runLoud, runSilent, exists } from "./shell.js";

// ─── Repository ───────────────────────────────────────────────────────────────
export function cloneOrPull() {
    const { GITHUB_URL, GITHUB_TOKEN } = process.env;
    if (!GITHUB_URL || !GITHUB_TOKEN) fail("GITHUB_URL and GITHUB_TOKEN are required");
    const url = `https://oauth2:${GITHUB_TOKEN}@${GITHUB_URL.replace("https://","")}`;

    section("⎇", "Repository");
    if (!exists(REPO_PATH)) {
        const s = spinner(`Cloning  ${c.dim}${GITHUB_URL}${c.reset}`);
        try { run(`git clone --branch ${GITHUB_BRANCH} ${url} ${REPO_PATH}`, "/app"); s.stop(true, `Cloned → ${REPO_PATH}`); }
        catch(e) { s.stop(false,"Clone failed"); fail(e.message); }
    } else {
        const s = spinner("Pulling latest");
        try {
            run("git fetch --all"); run(`git reset --hard origin/${GITHUB_BRANCH}`); run("git clean -fd");
            const hash = runSilent("git rev-parse --short HEAD");
            const msg  = runSilent("git log -1 --pretty=%s").slice(0,55);
            s.stop(true, `${c.yellow}${hash}${c.reset}  ${c.dim}${msg}${c.reset}`);
        } catch(e) { s.stop(false,"Pull failed"); fail(e.message); }
    }
}

// ─── Dependencies ─────────────────────────────────────────────────────────────
export function installDeps(pm) {
    section("◈", "Dependencies");
    const cmds = { pnpm:"pnpm install --frozen-lockfile", yarn:"yarn install --frozen-lockfile", npm:"npm install --legacy-peer-deps" };
    const s = spinner(`${pm} install`), t = Date.now();
    try { run(cmds[pm]); s.stop(true, `Installed  ${c.gray}${elapsed(t)}${c.reset}`); }
    catch(e) { s.stop(false,"Install failed"); fail(e.message); }
}

// ─── Build ────────────────────────────────────────────────────────────────────
export function build(pm) {
    const hasTurbo = exists(`${REPO_PATH}/turbo.json`);
    const cmds = hasTurbo
        ? { pnpm:"pnpm turbo run build", yarn:"yarn turbo run build", npm:"npx turbo run build" }
        : { pnpm:"pnpm build",           yarn:"yarn build",           npm:"npm run build" };
    log(`${c.gray}cmd${c.reset}  ${c.bWhite}${cmds[pm]}${c.reset}`); console.log();
    const t = Date.now();
    try { runLoud(cmds[pm]); console.log(); log(`${c.bGreen}✓${c.reset}  Build complete  ${c.gray}${elapsed(t)}${c.reset}`); }
    catch(e) { console.log(); fail(`Build failed after ${elapsed(t)}\n\n${e.message}`); }
}

// ─── Copy Static Output to NGINX ──────────────────────────────────────────────
// Only pre-rendered / static files go to NGINX. SSR content stays in the build
// dir and is served by the framework's own Node server.
export function copyStaticOutput(staticPath) {
    const paths = Array.isArray(staticPath) ? staticPath : [staticPath];
    const s = spinner(`Syncing static output`);
    try {
        run(`rm -rf ${OUTPUT_DIR}/* || true`, "/");
        run(`mkdir -p ${OUTPUT_DIR}`, "/");
        for (const p of paths) {
            const src = `${REPO_PATH}/${p}`;
            if (!exists(src)) {
                debug(`Static path not found, skipping: ${src}`);
                continue;
            }
            run(`cp -r ${src}/. ${OUTPUT_DIR}/`, "/");
        }
        s.stop(true, `Static files → ${c.bCyan}${OUTPUT_DIR}${c.reset}`);
    } catch(e) { s.stop(false,"Copy failed"); fail(e.message); }
}
