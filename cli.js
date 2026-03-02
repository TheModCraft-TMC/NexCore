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
const PUSH_TURBO_CONFIG    = process.env.PUSH_TURBO_CONFIG    !== "false";
const COMMIT_TURBO_CHANGES = process.env.COMMIT_TURBO_CHANGES !== "false";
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
        white:    `${ESC}[37m`, gray:     `${ESC}[90m`,
        bRed:     `${ESC}[91m`, bGreen:   `${ESC}[92m`,  bYellow:  `${ESC}[93m`,
        bBlue:    `${ESC}[94m`, bMagenta: `${ESC}[95m`,  bCyan:    `${ESC}[96m`,
        bWhite:   `${ESC}[97m`,
    };

// ─── Box drawing ──────────────────────────────────────────────────────────────
const B = { tl:"╭",tr:"╮",bl:"╰",br:"╯",h:"─",v:"│",ml:"├",mr:"┤" };
const stripAnsi = s => String(s).replace(/\x1b\[[0-9;]*m/g, "");
const plainLen  = s => stripAnsi(s).length;
const termW     = () => Math.min(process.stdout.columns || 80, 76);

function padEnd(s, n) {
    const d = n - plainLen(s); return d > 0 ? s + " ".repeat(d) : s;
}
function center(s, w) {
    const p = w - plainLen(s), l = Math.floor(p/2), r = p - l;
    return " ".repeat(Math.max(0,l)) + s + " ".repeat(Math.max(0,r));
}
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

// ─── Spinner ──────────────────────────────────────────────────────────────────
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
            const icon = ok ? `${c.bGreen}✓${c.reset}` : `${c.bRed}✗${c.reset}`;
            const text = ok ? `${c.white}${msg||lbl}${c.reset}` : `${c.bRed}${msg||lbl}${c.reset}`;
            process.stdout.write(`\r  ${icon} ${text}                              \n`);
        }
    };
}

// ─── Section / Log ────────────────────────────────────────────────────────────
function section(icon, title, color=c.bCyan) {
    console.log();
    console.log(`${color}${c.bold}  ${icon}  ${title}${c.reset}`);
    console.log(`${c.gray}  ${"─".repeat(Math.min(termW()-6,58))}${c.reset}`);
}
const log   = (...a) => console.log("  ", ...a);
const debug = (...a) => DEBUG && console.log(`  ${c.magenta}◆${c.reset}  ${c.dim}`, ...a, c.reset);
const warn  = (...a) => console.log(`  ${c.yellow}▲${c.reset}  ${c.yellow}`, ...a, c.reset);
const fail  = (msg, code=1) => {
    console.log();
    console.log(box([`${c.bRed}${msg}${c.reset}`], { title:"FATAL", color:c.red, width:termW() }));
    console.log();
    process.exit(code);
};

const elapsed = (t=deployStart) => { const ms=Date.now()-t; return ms<1000?`${ms}ms`:`${(ms/1000).toFixed(1)}s`; };
const ts      = () => new Date().toLocaleTimeString("en-US",{ hour12:false });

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
function loadJSON(f, def={}) {
    try { return exists(f) ? JSON.parse(fs.readFileSync(f,"utf-8")) : def; }
    catch(e) { warn(`Failed to parse ${f}: ${e.message}`); return def; }
}
function saveJSON(f, d) { fs.writeFileSync(f, JSON.stringify(d,null,2)); }

// ─── Framework Registry ───────────────────────────────────────────────────────
const FRAMEWORKS = [
    {
        id: "nextjs", name: "Next.js", icon: "▲", color: c.bWhite, preset: "nextjs",
        configs: ["next.config.js","next.config.mjs","next.config.ts"],
        outputPath(root) {
            const raw = readRaw(`${root}/next.config.js`) || readRaw(`${root}/next.config.mjs`) || readRaw(`${root}/next.config.ts`);
            return raw.includes("standalone") ? ".next/standalone" : "dist";
        },
        serverCmd(root, port) {
            const raw = readRaw(`${root}/next.config.js`) || readRaw(`${root}/next.config.mjs`) || "";
            return raw.includes("standalone")
                ? { cmd:"node", args:[".next/standalone/server.js"],   env:{ PORT:String(port) } }
                : { cmd:"npx",  args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "ready",
    },
    {
        id: "astro", name: "Astro", icon: "✦", color: c.bMagenta, preset: "astro",
        configs: ["astro.config.mjs","astro.config.js","astro.config.ts"],
        outputPath() { return "dist"; },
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
        serverCmd(root, port) {
            const raw = readRaw(`${root}/svelte.config.js`) || readRaw(`${root}/svelte.config.ts`);
            return raw.includes("adapter-node")
                ? { cmd:"node", args:["build/index.js"], env:{ PORT:String(port), HOST:"127.0.0.1" } }
                : { cmd:"npx",  args:["serve","dist","-l",String(port)], env:{} };
        },
        serverReady: "listening",
    },
    {
        id: "vue", name: "Vue / Vite", icon: "⚡", color: c.bYellow, preset: "vue",
        configs: ["vite.config.js","vite.config.ts"],
        outputPath() { return "dist"; },
        serverCmd(_root, port) {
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

    // Define mandatory keys for TMC V3
    const insertions = fileName.includes("next.config")
        ? { distDir: "dist", trailingSlash: true }
        : { outDir: "dist" };

    for (const [key, value] of Object.entries(insertions)) {
        const valStr = typeof value === "string" ? `"${value}"` : value;

        // 1. Check if key already exists (e.g., distDir: 'build')
        const keyRegex = new RegExp(`${key}\\s*:\\s*['"\`][^'"\`]+['"\`]`, "g");

        if (keyRegex.test(content)) {
            // Update existing key
            content = content.replace(keyRegex, `${key}: ${valStr}`);
        } else {
            // 2. Inject new key ONLY inside the config object
            // Look for the start of the config definition
            const configStart = content.match(/(const\s+\w+\s*=\s*\{|export\s+default\s*\{)/);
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

// ─── Main Logic ───────────────────────────────────────────────────────────────
function pushPreset(fw) {
    if (!PUSH_TURBO_CONFIG) { debug("Preset push disabled"); return; }
    const presetDir = `${PRESETS_DIR}/${fw.preset}`;
    if (!fs.existsSync(presetDir)) { warn(`Preset dir not found: ${presetDir}`); return; }

    section("⬡", "Preset Sync", c.bBlue);
    let changed = false;

    for (const file of fs.readdirSync(presetDir)) {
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

function installDeps(pm) {
    section("◈", "Dependencies");
    const cmds = { pnpm:"pnpm install --frozen-lockfile", yarn:"yarn install --frozen-lockfile", npm:"npm install --legacy-peer-deps" };
    const s = spinner(`${pm} install`), t = Date.now();
    try { run(cmds[pm]); s.stop(true, `Installed  ${c.gray}${elapsed(t)}${c.reset}`); }
    catch(e) { s.stop(false,"Install failed"); fail(e.message); }
}

function build(pm) {
    const hasTurbo = exists(`${REPO_PATH}/turbo.json`);
    const cmds = hasTurbo
        ? { pnpm:"pnpm turbo run build", yarn:"yarn turbo run build", npm:"npx turbo run build" }
        : { pnpm:"pnpm build",           yarn:"yarn build",           npm:"npm run build" };
    log(`${c.gray}cmd${c.reset}  ${c.bWhite}${cmds[pm]}${c.reset}`); console.log();
    const t = Date.now();
    try { runLoud(cmds[pm]); console.log(); log(`${c.bGreen}✓${c.reset}  Build complete  ${c.gray}${elapsed(t)}${c.reset}`); }
    catch(e) { console.log(); fail(`Build failed after ${elapsed(t)}\n\n${e.message}`); }
}

function copyOutput(outputPath) {
    const src = `${REPO_PATH}/${outputPath}`;
    if (!exists(src)) fail(`Build output not found: ${src}`);
    const s = spinner(`Syncing output`);
    try {
        run(`rm -rf ${OUTPUT_DIR}/* || true`, "/");
        run(`mkdir -p ${OUTPUT_DIR}`, "/");
        run(`cp -r ${src}/. ${OUTPUT_DIR}/`, "/");
        s.stop(true, `Deployed to ${c.bCyan}${OUTPUT_DIR}${c.reset}`);
    } catch(e) { s.stop(false,"Copy failed"); fail(e.message); }
}

function startFrameworkServer(fw) {
    if (frameworkProcess) {
        try { process.kill(frameworkProcess.pid, "SIGTERM"); } catch {}
    }
    const { cmd, args, env } = fw.serverCmd(REPO_PATH, FRAMEWORK_PORT);
    const fullEnv = { ...process.env, ...env };
    section("⇄", "Framework Server", c.bMagenta);
    const s = spinner("Waiting for server");

    // NOTE: Removed leading "-" from PID in kill, and using normal spawn
    frameworkProcess = spawn(cmd, args, { cwd:REPO_PATH, env:fullEnv, stdio:"pipe" });

    return new Promise(resolve => {
        const timeout = setTimeout(() => { s.stop(true, `Started (assumed)`); resolve(); }, 10000);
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
    if (nginxProcess) { try { process.kill(nginxProcess.pid, "SIGTERM"); } catch {} }
    const s = spinner("Starting NGINX");
    try {
        nginxProcess = spawn("nginx", ["-g","daemon off;"], { stdio:"inherit" });
        s.stop(true, `NGINX active`);
    } catch(e) { s.stop(false, `NGINX failed`); }
}

async function deploy() {
    deployStart = Date.now();
    cloneOrPull();
    process.chdir(REPO_PATH);
    let fw = detectFramework();
    if (!fw) fail("No framework detected");
    pushPreset(fw);
    fw = detectFramework();
    const pm = exists(`${REPO_PATH}/pnpm-lock.yaml`) ? "pnpm" : (exists(`${REPO_PATH}/yarn.lock`) ? "yarn" : "npm");
    installDeps(pm);
    build(pm);
    copyOutput(fw.outputPath(REPO_PATH));
    await startFrameworkServer(fw);
    await restartNginx();
}

// ─── Entry ────────────────────────────────────────────────────────────────────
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