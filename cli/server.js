import { spawn } from "child_process";
import fs         from "fs";
import path       from "path";
import net        from "net";
import { REPO_PATH, OUTPUT_DIR, PRESETS_DIR, FRAMEWORK_PORT, state } from "./config.js";
import { c, section, spinner } from "./ui.js";

const NGINX_DIR  = new URL("./nginx", import.meta.url).pathname;
const CACHE_DIR  = path.join(OUTPUT_DIR, "__ssr_cache__");

// ─── Framework Server ─────────────────────────────────────────────────────────
// `npx <bin>` would download a package from the registry when the project does
// not ship it. Run the project's own node_modules/.bin entry instead, and when
// it is missing let npx fail rather than fetch code at runtime.
export function resolveServerCommand(root, cmd, args) {
    if (cmd !== "npx" || !args.length) return { cmd, args };
    const local = path.join(root, "node_modules", ".bin", args[0]);
    if (fs.existsSync(local)) return { cmd: local, args: args.slice(1) };
    return { cmd: "npx", args: ["--no-install", ...args] };
}

export async function startFrameworkServer(fw) {
    if (state.frameworkProcess) {
        try { process.kill(state.frameworkProcess.pid, "SIGTERM"); } catch {}
    }

    const preset = fw.core.server.cmd(REPO_PATH, FRAMEWORK_PORT);
    const { cmd, args } = resolveServerCommand(REPO_PATH, preset.cmd, preset.args);
    const env = preset.env;
    // Force bind to 127.0.0.1 to match Nginx proxy_pass
    const fullEnv = { ...process.env, ...env, HOST: "127.0.0.1", HOSTNAME: "127.0.0.1" };

    section("⇄", "Framework Server", c.bMagenta);
    const s = spinner("Starting framework server");

    state.frameworkProcess = spawn(cmd, args, { cwd: REPO_PATH, env: fullEnv, stdio: "pipe" });

    // Always log framework output in case of startup errors
    state.frameworkProcess.stdout.on("data", d => {
        if (process.env.DEBUG === "true") process.stdout.write(`${c.dim}[fw]${c.reset} ${d}`);
    });
    state.frameworkProcess.stderr.on("data", d => {
        process.stderr.write(`${c.red}[fw]${c.reset} ${d}`);
    });

    state.frameworkProcess.on("error", error => {
        console.error(`\n${c.bRed}✗${c.reset}  Framework server could not start: ${error.message}`);
    });

    state.frameworkProcess.on("exit", (code) => {
        if (code !== 0 && code !== null)
            console.error(`\n${c.bRed}✗${c.reset}  Framework server exited with code ${code}`);
    });

    // Wait for the port to become active
    return new Promise((resolve) => {
        const timeout = setTimeout(() => {
            s.stop(false, "Framework server timed out (30s)");
            resolve();
        }, 30000);

        const checkPort = () => {
            const socket = new net.Socket();
            socket.setTimeout(400);
            socket.on("connect", () => {
                socket.destroy();
                clearTimeout(timeout);
                s.stop(true, `Listening on :${FRAMEWORK_PORT}`);
                resolve();
            });
            socket.on("error", () => {
                socket.destroy();
                setTimeout(checkPort, 500);
            });
            socket.connect(FRAMEWORK_PORT, "127.0.0.1");
        };

        checkPort();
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
        proxy_set_header Accept-Encoding "";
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

    const cleanMainConf = `
worker_processes  auto;
error_log  logs/error.log;
events {
    worker_connections  1024;
}
http {
    include       mime.types;
    default_type  application/octet-stream;
    sendfile        on;
    keepalive_timeout  65;

    # Our framework configurations
    include sites-enabled/*;
}
`;
    fs.writeFileSync(path.join(mainConfDir, "nginx.conf"), cleanMainConf);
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

        state.nginxProcess = spawn("/usr/local/openresty/bin/openresty", ["-g", "daemon off;"], { stdio: "inherit" });

        const hasDiskCache = !!fw.core.routes?.types?.ssr?.diskCache;
        s.stop(true, `OpenResty → static + ${hasDiskCache ? "Lua SSR cache + " : ""}proxy :${FRAMEWORK_PORT}`);
    } catch(e) {
        s.stop(false, `OpenResty failed: ${e.message}`);
    }
}
