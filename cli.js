#!/usr/bin/env node
import { execSync, spawn } from "child_process";
import fs from "fs";
import http from "http";

/* ---------------- CONFIG ---------------- */

const args = process.argv.slice(2);
const REPO_PATH = "/app/repo";
const STATE_FILE = "/app/.deploy-state.json";
const NGINX_UPSTREAM_FILE = "/etc/nginx/conf.d/upstream.conf";
const servers = {};

let activePort = 3000;
let standbyPort = 3001;
let deploying = false;

/* ---------------- UTIL ---------------- */

function run(cmd, options = {}) {
    console.log(`👉 ${cmd}`);
    execSync(cmd, { stdio: "inherit", ...options });
}

function detectPackageManager() {
    if (fs.existsSync(`${REPO_PATH}/pnpm-lock.yaml`)) return "pnpm";
    if (fs.existsSync(`${REPO_PATH}/yarn.lock`)) return "yarn";
    if (fs.existsSync(`${REPO_PATH}/package-lock.json`)) return "npm";
    return "npm";
}

function printVersion() {
    console.log("⚡ Booting CLI...");
    console.log("Node:", execSync("node -v").toString().trim());
    console.log("npm:", execSync("npm -v").toString().trim());
}

/* ---------------- STATE ---------------- */

function loadState() {
    if (fs.existsSync(STATE_FILE)) {
        const data = JSON.parse(fs.readFileSync(STATE_FILE));
        activePort = data.activePort;
        standbyPort = activePort === 3000 ? 3001 : 3000;
    }
}

function saveState() {
    fs.writeFileSync(
        STATE_FILE,
        JSON.stringify({ activePort }, null, 2)
    );
}

/* ---------------- NGINX ---------------- */

function updateNginxUpstream(port) {
    const config = `
upstream next_app {
    server 127.0.0.1:${port};
}

server {
    listen 80;

    location / {
        proxy_pass http://next_app;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        proxy_cache_bypass $http_upgrade;
    }
}
`;
    fs.writeFileSync(NGINX_UPSTREAM_FILE, config);
}

function reloadNginx() {
    run("nginx -s reload");
}

function clearNginxCache() {
    run("rm -rf /var/cache/nginx/*");
}

/* ---------------- REPO ---------------- */

function cloneOrUpdateRepo() {
    const { GITHUB_URL, GITHUB_TOKEN, GITHUB_BRANCH = "main" } = process.env;

    if (!fs.existsSync(REPO_PATH)) {
        if (!GITHUB_URL || !GITHUB_TOKEN) {
            console.error("Missing GitHub credentials");
            process.exit(1);
        }

        run(
            `git clone --branch ${GITHUB_BRANCH} https://oauth2:${GITHUB_TOKEN}@${GITHUB_URL.replace(
                "https://",
                ""
            )} ${REPO_PATH}`
        );
        return;
    }

    process.chdir(REPO_PATH);
    execSync("git fetch", { stdio: "ignore" });

    const local = execSync("git rev-parse HEAD").toString().trim();
    const remote = execSync(`git rev-parse origin/${GITHUB_BRANCH}`).toString().trim();

    if (local !== remote) {
        run(`git reset --hard origin/${GITHUB_BRANCH}`);
        run("git clean -fd");
    }
}

/* ---------------- INSTALL + BUILD ---------------- */

function installDependencies(pkg) {
    if (pkg === "npm") run("npm install --legacy-peer-deps");
    if (pkg === "pnpm") run("pnpm install --frozen-lockfile");
    if (pkg === "yarn") run("yarn install --frozen-lockfile");
}

function runBuild(pkg) {
    const hasTurbo =
        fs.existsSync(`${REPO_PATH}/turbo.json`) ||
        fs.existsSync(`${REPO_PATH}/turbo.config.js`);

    if (hasTurbo) {
        console.log("🔷 Turborepo detected");
        if (pkg === "npm") run("npx turbo run build");
        if (pkg === "pnpm") run("pnpm turbo run build");
        if (pkg === "yarn") run("yarn turbo run build");
    } else {
        if (pkg === "npm") run("npm run build");
        if (pkg === "pnpm") run("pnpm run build");
        if (pkg === "yarn") run("yarn build");
    }
}

/* ---------------- SERVER CONTROL ---------------- */

function startServer(name, command, args = [], cwd = REPO_PATH) {
    if (servers[name]) {
        servers[name].kill();
    }

    const proc = spawn(command, args, {
        cwd,
        stdio: "inherit",
        env: process.env
    });

    servers[name] = proc;

    proc.on("exit", code => {
        console.log(`${name} exited (${code})`);
        delete servers[name];

        if (name.startsWith("next-") && !deploying) {
            const port = name.split("-")[1];
            setTimeout(() => startNext(port), 2000);
        }
    });
}

function startNext(port) {
    const pkg = detectPackageManager();
    const args =
        pkg === "npm"
            ? ["run", "start", "--", "-p", port]
            : ["start", "-p", port];

    startServer(`next-${port}`, pkg, args);
}

function stopNext(port) {
    const key = `next-${port}`;
    if (servers[key]) {
        servers[key].kill();
        delete servers[key];
    }
}

/* ---------------- HEALTH ---------------- */

function waitForHealthy(port, timeout = 30000) {
    return new Promise((resolve, reject) => {
        const start = Date.now();

        function check() {
            http
                .get(`http://localhost:${port}/api/health`, res => {
                    if (res.statusCode === 200) resolve();
                    else retry();
                })
                .on("error", retry);
        }

        function retry() {
            if (Date.now() - start > timeout) reject();
            else setTimeout(check, 1000);
        }

        check();
    });
}

/* ---------------- DEPLOY ---------------- */

async function deploy() {
    if (deploying) {
        console.log("Deployment already in progress");
        return;
    }

    deploying = true;

    try {
        printVersion();
        cloneOrUpdateRepo();

        const pkg = detectPackageManager();
        installDependencies(pkg);
        runBuild(pkg);

        console.log(`Starting standby on ${standbyPort}`);
        startNext(standbyPort);

        await waitForHealthy(standbyPort);

        const oldPort = activePort;
        activePort = standbyPort;
        standbyPort = oldPort;

        updateNginxUpstream(activePort);
        clearNginxCache();
        reloadNginx();
        saveState();

        setTimeout(() => stopNext(standbyPort), 5000);

        console.log(`Deployment complete. Active: ${activePort}`);
    } catch {
        console.error("Deployment failed. Rolling back.");
        stopNext(standbyPort);
    }

    deploying = false;
}

/* ---------------- WATCH ---------------- */

function watchRepo(interval = 60) {
    setInterval(async () => {
        try {
            process.chdir(REPO_PATH);
            execSync("git fetch", { stdio: "ignore" });

            const local = execSync("git rev-parse HEAD").toString().trim();
            const remote = execSync("git rev-parse origin/main").toString().trim();

            if (local !== remote) {
                await deploy();
            }
        } catch {}
    }, interval * 1000);
}

/* ---------------- CLI ---------------- */

async function main() {
    loadState();
    updateNginxUpstream(activePort);

    startNext(activePort);

    if (args[0] === "deploy" || args[0] === "build") {
        await deploy();
        return;
    }

    if (args[0] === "watch" || !args[0]) {
        await deploy();
        watchRepo(60);
    }
}

main();