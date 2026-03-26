import { spawn } from "child_process";
import fs from "fs";
import { REPO_PATH, FRAMEWORK_PORT, state } from "./config.js";
import { c, section, spinner } from "./ui.js";

// ─── Framework Server ─────────────────────────────────────────────────────────
export function startFrameworkServer(fw) {
    if (state.frameworkProcess) {
        try { process.kill(state.frameworkProcess.pid, "SIGTERM"); } catch {}
    }
    const { cmd, args, env } = fw.serverCmd(REPO_PATH, FRAMEWORK_PORT);
    const fullEnv = { ...process.env, ...env };
    section("⇄", "Framework Server", c.bMagenta);
    const s = spinner("Waiting for server");

    state.frameworkProcess = spawn(cmd, args, { cwd:REPO_PATH, env:fullEnv, stdio:"pipe" });

    return new Promise(resolve => {
        const timeout = setTimeout(() => { s.stop(true, `Started (assumed)`); resolve(); }, 10000);
        const onData = (data) => {
            if (data.toString().toLowerCase().includes(fw.serverReady.toLowerCase())) {
                clearTimeout(timeout);
                s.stop(true, `Listening on :${FRAMEWORK_PORT}`);
                resolve();
            }
        };
        state.frameworkProcess.stdout.on("data", onData);
        state.frameworkProcess.stderr.on("data", onData);
    });
}

// ─── NGINX Config Generation ──────────────────────────────────────────────────
// Generates an NGINX config that:
//   1. Serves pre-rendered / static files directly from /usr/share/nginx/html
//   2. Proxies all other requests to the framework's Node server (SSR / dynamic)
function generateNginxConf(fw) {
    const port = FRAMEWORK_PORT;
    const prefix = fw.staticPrefix;

    // Framework-specific static asset location (e.g. /_next/, /_nuxt/, /assets/)
    const staticBlock = prefix ? `
    # ── Framework static assets ──
    location ${prefix} {
        alias /usr/share/nginx/html${prefix};
        access_log off;
        add_header Cache-Control "public, max-age=31536000, immutable";
        try_files $uri @framework;
    }
` : "";

    return `server {
    listen 80;
    server_name _;

    root /usr/share/nginx/html;
    index index.html;
${staticBlock}
    # ── Static file assets ──
    location ~* \\.(?:js|css|gif|jpe?g|png|webp|svg|ico|woff2?|ttf|mp4|webm)$ {
        access_log off;
        add_header Cache-Control "public, max-age=31536000, immutable";
        try_files $uri @framework;
    }

    # ── All requests: try pre-rendered static file, then fall back to framework ──
    location / {
        try_files $uri $uri/index.html @framework;
    }

    # ── Framework server (SSR / dynamic routes) ──
    location @framework {
        proxy_pass         http://127.0.0.1:${port};
        proxy_http_version 1.1;
        proxy_set_header   Upgrade    $http_upgrade;
        proxy_set_header   Connection 'upgrade';
        proxy_set_header   Host       $host;
        proxy_set_header   X-Real-IP  $remote_addr;
        proxy_set_header   X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header   X-Forwarded-Proto $scheme;
        proxy_cache_bypass $http_upgrade;
    }
}
`;
}

// ─── NGINX ────────────────────────────────────────────────────────────────────
export async function restartNginx(fw) {
    if (state.nginxProcess) { try { process.kill(state.nginxProcess.pid, "SIGTERM"); } catch {} }
    const s = spinner("Starting NGINX");
    try {
        const nginxConf = "/etc/nginx/sites-available/default";
        fs.writeFileSync(nginxConf, generateNginxConf(fw));
        state.nginxProcess = spawn("nginx", ["-g","daemon off;"], { stdio:"inherit" });
        s.stop(true, `NGINX active → static + proxy :${FRAMEWORK_PORT}`);
    } catch(e) { s.stop(false, `NGINX failed`); }
}
