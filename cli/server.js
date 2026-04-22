import { spawn } from "child_process";
import fs         from "fs";
import path       from "path";
import { REPO_PATH, OUTPUT_DIR, PRESETS_DIR, FRAMEWORK_PORT, state } from "./config.js";
import { c, section, spinner } from "./ui.js";

const NGINX_DIR  = new URL("./nginx", import.meta.url).pathname;
const CACHE_DIR  = path.join(OUTPUT_DIR, "__ssr_cache__");

// ─── Framework Server ─────────────────────────────────────────────────────────
export function startFrameworkServer(fw) {
    if (state.frameworkProcess) {
        try { process.kill(state.frameworkProcess.pid, "SIGTERM"); } catch {}
    }

    const { cmd, args, env } = fw.core.server.cmd(REPO_PATH, FRAMEWORK_PORT);
    const fullEnv = { ...process.env, ...env };

    section("⇄", "Framework Server", c.bMagenta);
    const s = spinner("Waiting for server");

    state.frameworkProcess = spawn(cmd, args, { cwd: REPO_PATH, env: fullEnv, stdio: "pipe" });

    state.frameworkProcess.on("exit", (code) => {
        if (code !== 0 && code !== null)
            console.error(`\n${c.bRed}✗${c.reset}  Framework server exited with code ${code}`);
    });

    return new Promise(resolve => {
        const timeout = setTimeout(() => {
            s.stop(true, `Started (assumed) — check framework logs if 502s occur`);
            resolve();
        }, 15000);

        const onData = (data) => {
            const line = data.toString();
            if (line.toLowerCase().includes(fw.core.server.readyString.toLowerCase())) {
                clearTimeout(timeout);
                s.stop(true, `Listening on :${FRAMEWORK_PORT}`);
                resolve();
            }
            if (process.env.DEBUG === "true") process.stdout.write(`[fw] ${line}`);
        };

        state.frameworkProcess.stdout.on("data", onData);
        state.frameworkProcess.stderr.on("data", onData);
    });
}

// ─── Token Replacement ────────────────────────────────────────────────────────
function applyTokens(str) {
    return str
        .replace(/__OUTPUT_DIR__/g, OUTPUT_DIR)
        .replace(/__CACHE_DIR__/g,  CACHE_DIR)
        .replace(/__PORT__/g,       String(FRAMEWORK_PORT));
}

// ─── NGINX Config Builder ─────────────────────────────────────────────────────
function generateNginxConf(fw) {
    const base       = fs.readFileSync(path.join(NGINX_DIR, "base.conf"),       "utf8");
    const presetConf = fs.readFileSync(path.join(PRESETS_DIR, fw.id, "nginx.conf"), "utf8");

    const hasDiskCache = !!fw.core.routes?.types?.ssr?.diskCache;
    const luaBlock = hasDiskCache
        ? buildLuaBlock()
        : "";

    const merged = base
        .replace("__PRESET_BLOCK__", presetConf.trim())
        .replace("__LUA_BLOCK__",    luaBlock.trim());

    return applyTokens(merged);
}

function buildLuaBlock() {
    const lua = fs.readFileSync(path.join(NGINX_DIR, "ssr_cache.lua"), "utf8");
    const indented = lua.split("\n").map(line => `        ${line}`).join("\n");

    return `
        # ── Lua SSR cache writer (ssr_cache.lua) ─────────────────────────────
        body_filter_by_lua_block {
${indented}
        }`;
}

// ─── OpenResty Config Guard ───────────────────────────────────────────────────
function prepareOpenRestyConfig() {
    const mainConfDir = "/usr/local/openresty/nginx/conf";
    const sitesDir    = path.join(mainConfDir, "sites-enabled");

    if (!fs.existsSync(sitesDir)) {
        fs.mkdirSync(sitesDir, { recursive: true });
    }

    const mainConfPath = path.join(mainConfDir, "nginx.conf");
    let content = fs.readFileSync(mainConfPath, "utf8");

    // Ensure our sites-enabled config is included in the main nginx.conf
    if (!content.includes("include sites-enabled/*;")) {
        // Insert include before the final '}' of the 'http' block
        const httpBlockEnd = content.lastIndexOf("}");
        if (httpBlockEnd !== -1) {
            content = content.slice(0, httpBlockEnd) + "    include sites-enabled/*;\n" + content.slice(httpBlockEnd);
            fs.writeFileSync(mainConfPath, content);
        }
    }
}

// ─── NGINX (OpenResty) ────────────────────────────────────────────────────────
export async function restartNginx(fw) {
    if (state.nginxProcess) {
        try { process.kill(state.nginxProcess.pid, "SIGTERM"); } catch {}
    }

    const s = spinner("Starting OpenResty");
    try {
        prepareOpenRestyConfig();

        const conf = generateNginxConf(fw);
        const sitesDir = "/usr/local/openresty/nginx/conf/sites-enabled";
        fs.writeFileSync(path.join(sitesDir, "default"), conf);

        // Run OpenResty Nginx in foreground
        state.nginxProcess = spawn("/usr/local/openresty/bin/openresty", ["-g", "daemon off;"], { stdio: "inherit" });

        const hasDiskCache = !!fw.core.routes?.types?.ssr?.diskCache;
        s.stop(true, `OpenResty → static + ${hasDiskCache ? "Lua SSR cache + " : ""}proxy :${FRAMEWORK_PORT}`);
    } catch(e) {
        s.stop(false, `OpenResty failed: ${e.message}`);
    }
}
