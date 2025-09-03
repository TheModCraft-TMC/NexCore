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
    const { GITHUB_URL, GITHUB_TOKEN } = process.env;
    if (!GITHUB_URL || !GITHUB_TOKEN) {
        console.error("❌ ERROR: GITHUB_URL and GITHUB_TOKEN must be set!");
        process.exit(1);
    }

    if (!fs.existsSync(REPO_PATH)) {
        console.log(`📥 Cloning repository into ${REPO_PATH}`);
        run(`git clone https://oauth2:${GITHUB_TOKEN}@${GITHUB_URL.replace("https://", "")} ${REPO_PATH}`);
    } else {
        console.log("📂 Repo exists, updating...");
        process.chdir(REPO_PATH);
        run("git fetch --all");
        run("git reset --hard origin/main"); // adjust branch if needed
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

    console.log("📤 Copying static assets to NGINX");
    run("rm -rf /usr/share/nginx/html/*");
    run("cp -r public/* /usr/share/nginx/html/ || true");
    run("mkdir -p /usr/share/nginx/html/_next");
    run("cp -r .next/* /usr/share/nginx/html/_next/ || true");
}

function serve() {
    process.chdir(REPO_PATH);

    console.log("🚀 Starting services...");
    const nginx = spawn("nginx", ["-g", "daemon off;"], { stdio: "inherit" });
    const pkgManager = detectPackageManager();
    const next = spawn(pkgManager, pkgManager === "npm" ? ["start"] : ["start"], { stdio: "inherit" });

    nginx.on("exit", code => process.exit(code));
    next.on("exit", code => process.exit(code));
}

function deploy() {
    build();
    serve();
}

switch (args[0]) {
    case "build":
        build();
        break;
    case "serve":
        serve();
        break;
    case "deploy":
    default:
        deploy();
        break;
}
