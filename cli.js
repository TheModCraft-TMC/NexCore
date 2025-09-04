#!/usr/bin/env node
import { execSync, spawn } from "child_process";
import fs from "fs";

const args = process.argv.slice(2);

function run(cmd, options = {}) {
    console.log(`👉 Running: ${cmd}`);
    execSync(cmd, { stdio: "inherit", ...options });
}

const REPO_PATH = "/app/repo";

function detectPackageManager() {
    if (fs.existsSync(`${REPO_PATH}/pnpm-lock.yaml`)) return "pnpm";
    if (fs.existsSync(`${REPO_PATH}/yarn.lock`)) return "yarn";
    if (fs.existsSync(`${REPO_PATH}/package-lock.json`)) return "npm";
    console.log("⚠️ No lockfile found, defaulting to npm");
    return "npm";
}

function cloneOrUpdateRepo() {
    const { GITHUB_URL, GITHUB_TOKEN, GITHUB_BRANCH = "main" } = process.env;
    if (!GITHUB_URL || !GITHUB_TOKEN) {
        console.error("❌ ERROR: GITHUB_URL and GITHUB_TOKEN must be set!");
        process.exit(1);
    }

    if (!fs.existsSync(REPO_PATH)) {
        console.log(`📥 Cloning repository into ${REPO_PATH}`);
        run(`git clone --branch ${GITHUB_BRANCH} https://oauth2:${GITHUB_TOKEN}@${GITHUB_URL.replace("https://", "")} ${REPO_PATH}`);
    } else {
        console.log("📂 Repo exists, pulling latest changes...");
        process.chdir(REPO_PATH);
        run("git fetch --all");
        run(`git reset --hard origin/${GITHUB_BRANCH}`);
        run("git clean -fd");
    }
}

function installDependencies(pkgManager) {
    console.log(`📦 Installing dependencies using ${pkgManager}`);
    switch (pkgManager) {
        case "pnpm":
            if (fs.existsSync(`${REPO_PATH}/package-lock.json`)) run("pnpm import"); // convert npm lock if exists
            run("pnpm install --frozen-lockfile");
            break;
        case "yarn":
            run("yarn install --frozen-lockfile");
            break;
        case "npm":
        default:
            run("npm install --legacy-peer-deps");
            break;
    }
}
function buildProject(pkgManager) {
    console.log(`🏗️ Building Next.js project using ${pkgManager}`);
    switch (pkgManager) {
        case "pnpm":
            run("pnpm build");
            break;
        case "yarn":
            run("yarn build");
        break;
        case "npm":
        default:
            run("npm run build");
            break;
    }
}

function build() {
    cloneOrUpdateRepo();
    process.chdir(REPO_PATH);

    const pkgManager = detectPackageManager();
    installDependencies(pkgManager);
    buildProject(pkgManager);

    console.log("🧹 Cleaning old NGINX assets...");
    run("rm -rf /usr/share/nginx/html/*");
    // Copy public folder (images, index.html, etc.)
    console.log("📤 Copying public assets to NGINX");
    run("cp -r public/* /usr/share/nginx/html/ || true");
    // Copy Next.js static assets correctly
    console.log("📤 Copying Next.js static assets to NGINX");
    run("mkdir -p /usr/share/nginx/html/_next");
    run("cp -r build/static/* /usr/share/nginx/html/_next/ || true");

}

function serve() {
    console.log("🚀 Starting NGINX and Next.js server...");

    const pkgManager = detectPackageManager();
    const next = spawn(pkgManager, pkgManager === "npm" ? ["run", "start"] : ["start"], {
        stdio: "inherit",
        cwd: REPO_PATH
    });

    const nginx = spawn("nginx", ["-g", "daemon off;"], { stdio: "inherit" });

    next.on("exit", code => process.exit(code));
    nginx.on("exit", code => process.exit(code));
}


function deploy() {
    build();
    serve();

    setTimeout(() => printLastNginxRequests(30), 5000);
}


function watchRepo(interval = 60) { // check every 60s
    setInterval(() => {
        console.log("🔄 Checking for updates...");
        try {
            process.chdir(REPO_PATH);
            run("git fetch");
            const local = execSync("git rev-parse HEAD").toString().trim();
            const remote = execSync("git rev-parse origin/main").toString().trim();
            if (local !== remote) {
                console.log("⚡ New commit detected, redeploying...");
                deploy();
            }
        } catch (err) {
            console.error("❌ Error while watching repo:", err.message);
        }
    }, interval * 1000);
}

function printLastNginxRequests(lines = 30) {
    const logFile = "/var/log/nginx/access.log"; // adjust if needed
    try {
        const output = execSync(`tail -n ${lines} ${logFile}`, { encoding: "utf-8" });
        console.log("📄 Last Nginx requests:\n" + output);
    } catch (err) {
        console.error("❌ Failed to read Nginx access log:", err.message);
    }
}


switch (args[0]) {
    case "build":
        build();
        break;
    case "serve":
        serve();
        break;
    case "deploy":
        deploy();
        break;
    case "watch":
    default:
        deploy();
        watchRepo(60); // check every 60s
        break;

}
