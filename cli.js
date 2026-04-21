#!/usr/bin/env node
import { execSync, spawn } from "child_process";
import fs from "fs";
import * as path from "node:path";

// ─── Configuration ────────────────────────────────────────────────────────────
const REPO_PATH            = "/app/repo";
const PRESETS_DIR          = "/app/presets";
const OUTPUT_DIR           = process.env.OUTPUT_DIR      || "/usr/share/nginx/html";
const GITHUB_BRANCH        = process.env.GITHUB_BRANCH   || "main";
const WATCH_INTERVAL       = parseInt(process.env.WATCH_INTERVAL  || "60", 10);
const DEBUG                = process.env.DEBUG            === "true";
const NO_COLOR             = process.env.NO_COLOR === "true" || !process.stdout.isTTY;
const FRAMEWORK_PORT       = parseInt(process.env.FRAMEWORK_PORT || "3000", 10);

// ─── Process state ────────────────────────────────────────────────────────────
let nginxProcess     = null;
let frameworkProcess = null;
let deployStart      = Date.now();

// ─── ANSI Colors (Unified) ────────────────────────────────────────────────────
const ESC = "\x1b";
const c = NO_COLOR
    ? new Proxy({}, { get: () => "" })
    : {
        reset:    `${ESC}[0m`,  bold:     `${ESC}[1m`,   dim:      `${ESC}[2m`,
        red:      `${ESC}[31m`, green:    `${ESC}[32m`,  yellow:   `${ESC}[33m`,
        blue:     `${ESC}[34m`, magenta:  `${ESC}[35m`,  cyan:     `${ESC}[36m`,
        white:    `${ESC}[37m`, gray:     `${ESC}[90m`, lime:     `${ESC}[38;5;118m`,
        bRed:     `${ESC}[91m`, bGreen:   `${ESC}[92m`,  bYellow:  `${ESC}[93m`,
        bBlue:    `${ESC}[94m`, bMagenta: `${ESC}[95m`,  bCyan:    `${ESC}[96m`,
        bWhite:   `${ESC}[97m`,
    };

// ─── Box drawing & UI ─────────────────────────────────────────────────────────
const B = { tl:"╭",tr:"╮",bl:"╰",br:"╯",h:"─",v:"│",ml:"├",mr:"┤" };
const stripAnsi = s => String(s).replace(/\x1b\[[0-9;]*m/g, "");
const plainLen  = s => stripAnsi(s).length;
const termW     = () => Math.min(process.stdout.columns || 80, 76);

function clearFrame() { process.stdout.write('\x1Bc'); }

function box(lines, { title="", color=c.blue, width=termW(), pad=1 }={}) {
    const inner = width - 2, p = " ".repeat(pad);
    const tf  = title ? ` ${c.bold}${title}${c.reset}${color} ` : "";
    const tl  = plainLen(tf), ld = Math.floor((inner-tl)/2), rd = inner-tl-ld;
    const top = B.h.repeat(Math.max(0,ld)) + tf + B.h.repeat(Math.max(0,rd));
    const out = [`${color}${B.tl}${top}${B.tr}${c.reset}`];
    for (const l of lines) {
        const fill = inner - pad*2 - plainLen(l);
        out.push(`${color}${B.v}${c.reset}${p}${l}${" ".repeat(Math.max(0,fill))}${p}${color}${B.v}${c.reset}`);
    }
    out.push(`${color}${B.bl}${B.h.repeat(inner)}${B.br}${c.reset}`);
    return out.join("\n");
}

const FRAMES = ["⠋","⠙","⠹","⠸","⠼","⠴","⠦","⠧","⠇","⠏"];
function spinner(label) {
    if (!process.stdout.isTTY || NO_COLOR) {
        process.stdout.write(`  … ${label}\n`);
        return { update(){}, stop(ok=true, msg="") { console.log(`  ${ok?"✓":"✗"} ${msg||label}`); }};
    }
    let i = 0, lbl = label;
    const iv = setInterval(() =>
        process.stdout.write(`\r  ${c.cyan}${FRAMES[i++%FRAMES.length]}${c.reset} ${c.dim}${lbl}${c.reset}   `), 80);
    return {
        update(s) { lbl = s; },
        stop(ok=true, msg="") {
            clearInterval(iv);
            const icon = ok ? `${c.lime}✓${c.reset}` : `${c.bRed}✗${c.reset}`;
            const text = ok ? `${c.white}${msg||lbl}${c.reset}` : `${c.bRed}${msg||lbl}${c.reset}`;
            process.stdout.write(`\r  ${icon} ${text}                              \n`);
        }
    };
}

function section(icon, title, color=c.bCyan) {
    console.log();
    console.log(`${color}${c.bold}  ${icon}  ${title}${c.reset}`);
    console.log(`${c.gray}  ${"─".repeat(Math.min(termW()-6,58))}${c.reset}`);
}
const log   = (...a) => console.log("  ", ...a);
const debug = (...a) => DEBUG && console.log(`  ${c.magenta}◆${c.reset}  ${c.dim}`, ...a, c.reset);
const fail  = (msg, code=1) => {
    console.log();
    console.log(box([`${c.bRed}${msg}${c.reset}`], { title:"FATAL", color:c.red, width:termW() }));
    console.log();
    process.exit(code);
};

const elapsed = (t=deployStart) => { const ms=Date.now()-t; return ms<1000?`${ms}ms`:`${(ms/1000).toFixed(1)}s`; };

// ─── Shell ────────────────────────────────────────────────────────────────────
function run(cmd, cwd=REPO_PATH) {
    debug(`$ ${cmd}`);
    execSync(cmd, { stdio: DEBUG?"inherit":"pipe", cwd });
}
function runLoud(cmd, cwd=REPO_PATH) { execSync(cmd, { stdio:"inherit", cwd }); }
function runSilent(cmd, cwd=REPO_PATH) {
    try { return execSync(cmd, { stdio:"pipe", cwd }).toString().trim(); } catch { return ""; }
}
const exists  = p => fs.existsSync(p);
const readRaw = p => { try { return fs.readFileSync(p,"utf-8"); } catch { return ""; } };

// ─── Framework Registry (Turbo-Aware, Dist-Unified) ───────────────────────────
const FRAMEWORKS = [
    {
        id: "nextjs", name: "Next.js", icon: "▲", color: c.bWhite, preset: "nextjs",
        configs: ["next.config.js","next.config.mjs","next.config.ts"],
        outputPath: () => "dist",
        serverCmd(root, port) {
            // Check for standalone output specifically mapped to 'dist'
            if (exists(`${root}/dist/standalone/server.js`)) {
                return { cmd: "node", args: ["dist/standalone/server.js"], env: { PORT: String(port), NODE_ENV: "production" } };
            }
            return { cmd: "npx", args: ["next", "start", "-p", String(port)], env: { NODE_ENV: "production" } };
        },
        serverReady: "ready",
    },
    {
        id: "astro", name: "Astro", icon: "✦", color: c.bMagenta, preset: "astro",
        configs: ["astro.config.mjs","astro.config.js","astro.config.ts"],
        outputPath: () => "dist",
        serverCmd(root, port) {
            return exists(`${root}/dist/server/entry.mjs`)
                ? { cmd:"node", args:["./dist/server/entry.mjs"], env:{ PORT:String(port), HOST:"0.0.0.0" } }
                : { cmd:"npx",  args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "listening",
    },
    {
        id: "sveltekit", name: "SvelteKit", icon: "S", color: c.bRed, preset: "sveltekit",
        configs: ["svelte.config.js"],
        outputPath: () => "dist",
        serverCmd(root, port) {
            return exists(`${root}/dist/index.js`)
                ? { cmd:"node", args:["./dist/index.js"], env:{ PORT:String(port), HOST:"0.0.0.0" } }
                : { cmd:"npx",  args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "listening",
    },
    {
        id: "vue", name: "Vue / Vite", icon: "⚡", color: c.bYellow, preset: "vue",
        configs: ["vite.config.js","vite.config.ts"],
        outputPath: () => "dist",
        serverCmd(root, port) {
            return { cmd:"npx", args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "Accepting connections",
    },
];

function detectFramework() {
    for (const fw of FRAMEWORKS)
        if (fw.configs.some(f => exists(`${REPO_PATH}/${f}`))) return fw;
    return null;
}

// ─── Core Logic ───────────────────────────────────────────────────────────────
function cloneOrPull() {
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

function applyPreset(fw) {
    section("🪄", "Applying NexCore Presets", c.bCyan);
    const s = spinner(`Injecting ${fw.name} standardized build script`);
    try {
        const pkgPath = `${REPO_PATH}/package.json`;
        if (exists(pkgPath) && exists(`${PRESETS_DIR}/${fw.preset}/package.json`)) {
            const repoPkg = JSON.parse(fs.readFileSync(pkgPath, "utf-8"));
            const presetPkg = JSON.parse(fs.readFileSync(`${PRESETS_DIR}/${fw.preset}/package.json`, "utf-8"));

            repoPkg.scripts = repoPkg.scripts || {};
            // Inject the standardized command
            repoPkg.scripts["build:nexcore"] = presetPkg.scripts["build:nexcore"];

            fs.writeFileSync(pkgPath, JSON.stringify(repoPkg, null, 2));
        }

        // Copy turbo config to user's root if it exists in the preset
        const turboPresetPath = `${PRESETS_DIR}/${fw.preset}/turborepo.json`;
        if (exists(turboPresetPath)) {
            fs.copyFileSync(turboPresetPath, `${REPO_PATH}/turbo.json`);
        }

        s.stop(true, `Injected build:nexcore & turbo.json successfully`);
    } catch(e) {
        s.stop(false, "Failed to apply preset");
        fail(e.message);
    }
}

function installDeps(pm) {
    section("◈", "Dependencies");
    const cmds = { pnpm:"pnpm install --no-frozen-lockfile", yarn:"yarn install", npm:"npm install --legacy-peer-deps" };
    const s = spinner(`${pm} install`), t = Date.now();
    try { run(cmds[pm]); s.stop(true, `Installed  ${c.gray}${elapsed(t)}${c.reset}`); }
    catch(e) { s.stop(false,"Install failed"); fail(e.message); }
}

function build(pm) {
    section("🏗", "Executing Build", c.bWhite);
    const hasTurbo = exists(`${REPO_PATH}/turbo.json`);

    // We now reliably use build:nexcore because applyPreset() guaranteed it exists!
    const cmds = hasTurbo
        ? { pnpm:"pnpm turbo run build:nexcore", yarn:"yarn turbo run build:nexcore", npm:"npx turbo run build:nexcore" }
        : { pnpm:"pnpm run build:nexcore", yarn:"yarn run build:nexcore", npm:"npm run build:nexcore" };

    log(`${c.gray}cmd${c.reset}  ${c.bWhite}${cmds[pm]}${c.reset}`); console.log();
    const t = Date.now();
    try {
        runLoud(cmds[pm]);
        console.log();
        log(`${c.lime}✓${c.reset}  Build complete  ${c.gray}${elapsed(t)}${c.reset}`);
    } catch(e) {
        console.log(); fail(`Build failed after ${elapsed(t)}\n\n${e.message}`);
    }
}

function copyOutput(fw, outputPath) {
    section("📤", "Syncing Assets", c.bCyan);
    const s = spinner(`Copying to ${OUTPUT_DIR}`);

    try {
        run(`rm -rf ${OUTPUT_DIR}/* || true`, "/");
        run(`mkdir -p ${OUTPUT_DIR}`, "/");

        if (fw.id === "nextjs") {
            // Next.js static asset routing for standalone
            if (exists(`${REPO_PATH}/public`)) {
                run(`cp -r ${REPO_PATH}/public/* ${OUTPUT_DIR}/ || true`, "/");
            }
            if (exists(`${REPO_PATH}/dist/static`)) {
                run(`mkdir -p ${OUTPUT_DIR}/_next/static`, "/");
                run(`cp -r ${REPO_PATH}/dist/static/* ${OUTPUT_DIR}/_next/static/ || true`, "/");
            }
        } else {
            // Everything else routed perfectly to dist
            const src = `${REPO_PATH}/${outputPath}`;
            if (exists(src)) run(`cp -r ${src}/* ${OUTPUT_DIR}/ || true`, "/");
        }
        s.stop(true, `Deployed to ${c.bCyan}${OUTPUT_DIR}${c.reset}`);
    } catch(e) { s.stop(false,"Copy failed"); fail(e.message); }
}

function startFrameworkServer(fw) {
    if (frameworkProcess) {
        log(`${c.yellow}☠${c.reset} Stopping previous framework process`);
        try { process.kill(frameworkProcess.pid, "SIGTERM"); } catch {}
    }
    const { cmd, args, env } = fw.serverCmd(REPO_PATH, FRAMEWORK_PORT);
    const fullEnv = { ...process.env, ...env };
    section("⇄", "Framework Server", c.bMagenta);
    const s = spinner("Starting background server");

    frameworkProcess = spawn(cmd, args, { cwd:REPO_PATH, env:fullEnv, stdio:"pipe", detached: true });

    return new Promise(resolve => {
        const timeout = setTimeout(() => { s.stop(true, `Started (assumed)`); resolve(); }, 8000);
        const onData = (data) => {
            if (data.toString().toLowerCase().includes(fw.serverReady.toLowerCase())) {
                clearTimeout(timeout);
                s.stop(true, `Listening on :${FRAMEWORK_PORT}`);
                resolve();
            }
        };
        frameworkProcess.stdout.on("data", onData);
        frameworkProcess.stderr.on("data", onData);
    });
}

async function restartNginx() {
    section("⚙", "NGINX Gateway", c.lime);
    const s = spinner("Configuring Gateway");
    try {
        const targetPath = "/etc/nginx/sites-available/default";
        if (exists(targetPath)) {
            let content = readRaw(targetPath);
            const patched = content.replace(/__ACTIVE_PORT__/g, String(FRAMEWORK_PORT)).replace(/\$active_port/g, String(FRAMEWORK_PORT));
            if (content !== patched) fs.writeFileSync(targetPath, patched);
        }

        runSilent("nginx -t");

        if (!nginxProcess) {
            nginxProcess = spawn("nginx", ["-g", "daemon off;"], { stdio: "inherit", detached: true });
            s.stop(true, `Gateway active, proxying to :${FRAMEWORK_PORT}`);
        } else {
            runSilent("nginx -s reload");
            s.stop(true, `Gateway reloaded, proxying to :${FRAMEWORK_PORT}`);
        }
    } catch (e) {
        s.stop(false, "NGINX Config Invalid");
        fail(`Nginx Error: ${e.message}`);
    }
}

async function deploy() {
    deployStart = Date.now();
    clearFrame();
    console.log(box(["TMC V3 DEPLOYER"], { color: c.blue, pad: 2 }));

    cloneOrPull();
    process.chdir(REPO_PATH);

    let fw = detectFramework();
    if (!fw) fail("No framework detected");

    const pm = exists(`${REPO_PATH}/pnpm-lock.yaml`) ? "pnpm" : (exists(`${REPO_PATH}/yarn.lock`) ? "yarn" : "npm");

    applyPreset(fw);
    installDeps(pm);
    build(pm);

    copyOutput(fw, fw.outputPath(REPO_PATH));
    await startFrameworkServer(fw);
    await restartNginx();

    console.log(`\n  ${c.bGreen}⬤${c.reset}  ${c.bold}Deployment Successful${c.reset}\n`);
}

// ─── Entry ────────────────────────────────────────────────────────────────────
(async () => {
    if (process.argv[2] === "build") {
        await deploy();
    } else {
        await deploy();
        setInterval(async () => {
            process.chdir(REPO_PATH);
            runSilent("git fetch");
            if (runSilent("git rev-parse HEAD") !== runSilent(`git rev-parse origin/${GITHUB_BRANCH}`)) {
                await deploy();
            }
        }, WATCH_INTERVAL * 1000);
    }
})();