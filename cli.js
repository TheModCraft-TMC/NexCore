#!/usr/bin/env node
import { execSync, spawn } from "child_process";
import fs from "fs";

const args = process.argv.slice(2);
const debugMode = process.env || false;

function run(cmd, options = {}) {
    console.log(`👉 Running: ${cmd}`);
    execSync(cmd, { stdio: "inherit", ...options });
}

const REPO_PATH = "/app/repo";
let nextProcess = null
let nginxProcess = null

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
    run("npm config set registry https://registry.npmjs.org/");
    switch (pkgManager) {
        case "pnpm":
            if (fs.existsSync(`${REPO_PATH}/package-lock.json`)) run("pnpm import");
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

function deployBuild() {
    cloneOrUpdateRepo();

    process.chdir(REPO_PATH);

    const pkgManager = detectPackageManager();
    installDependencies(pkgManager);
    buildProject(pkgManager);

    console.log("🔄 Restarting Next.js...");
    if (nextProcess != null) {
        console.log("☠️ Stoping current Next.js Process" + nextProcess);
        nextProcess.kill(-nextProcess.pid, "SIGTERM")
        nextProcess = null;
    }
    if (nextProcess == null) {
        try {
            nextProcess = spawn(detectPackageManager(), detectPackageManager() === "npm" ? ["run", "start"] : ["start"], {
                stdio: "inherit",
                cwd: REPO_PATH,
                detached: true,
            });
            console.log("NextJS restarted Successfully")
        } catch (err) {
            console.warn(`⚠️ Failed to start NextJS ${debugMode ? `${err.message}` : ""}`);
        }
    }
    if (nginxProcess == null) {
        try {
            console.log("🧹 Cleaning old NGINX assets...");
            run("rm -rf /usr/share/nginx/html/*");
            // Copy public folder (images, index.html, etc.)
            console.log("📤 Copying public assets to NGINX");
            run("cp -r public/* /usr/share/nginx/html/ || true");
            // Copy Next.js static assets correctly
            console.log("📤 Copying Next.js static assets to NGINX");
            run("mkdir -p /usr/share/nginx/html/_next");
            run("cp -r build/static/* /usr/share/nginx/html/_next/ || true");
            console.log("Nginx started Successfully");
            nginxProcess = spawn("nginx", ["-g", "daemon off;"], {stdio: "inherit", detached: true});
        } catch (err) {
            console.warn("Nginx failed to start");
        }
    }else {
        try {
            console.log("🔄 Restarting Nginx...");
            try {
                nginxProcess.kill(-nextProcess.pid, "SIGTERM")
                nginxProcess = null;
                console.log("Nginx stopped Successfully");
            }catch (e){
                console.error("Failed to stop Nginx");
            }
            try{
                console.log("🧹 Cleaning old NGINX assets...");
                run("rm -rf /usr/share/nginx/html/*");
                run("rm -rf /var/cache/nginx")
                // Copy public folder (images, index.html, etc.)
                console.log("📤 Copying public assets to NGINX");
                run("cp -r public/* /usr/share/nginx/html/ || true");
                // Copy Next.js static assets correctly
                console.log("📤 Copying Next.js static assets to NGINX");
                run("mkdir -p /usr/share/nginx/html/_next");
                run("cp -r build/static/* /usr/share/nginx/html/_next/ || true");
            } catch (e){
                console.error("Failed to clean Nginx");
            }
            try{
                if (nginxProcess == null) {
                    console.log("Starting Nginx...");
                    nginxProcess = spawn("nginx", ["-g", "daemon off;"], {stdio: "inherit", detached: true});
                    console.log("Nginx started Successfully");
                }
            }catch (e){
                console.error("Nginx failed to start");
            }
            console.log("🔄 Reloading Nginx...");
            spawn("nginx", ["-s", "reload"], {stdio: "inherit"});
        }catch(err) {
            console.warn(`⚠️ Failed to restart NGINX, it might not be running yet ${debugMode ? `${err.message}` : ""}`);
        }
    }
}

function initialServe() {
    try {
        if (isDirEmpty(REPO_PATH)) {
            console.log("🚀 Starting servers...");
            nextProcess = spawn(detectPackageManager(), detectPackageManager() === "npm" ? ["run", "start"] : ["start"], {
                stdio: "inherit",
                cwd: REPO_PATH,
                detached: true,
            });
            nginxProcess = spawn("nginx", ["-g", "daemon off;"], { stdio: "inherit",detached: true });
        }
    }catch (e){
        console.log("No repo is Currently downloaded");
    }
}

function watchRepo(interval = 60) {
    setInterval(() => {
        console.log("🔄 Checking for updates...");
        try {
            process.chdir(REPO_PATH);
            run("git fetch");
            const local = execSync("git rev-parse HEAD").toString().trim();
            const remote = execSync("git rev-parse origin/main").toString().trim();
            if (local !== remote) {
                console.log("⚡ New commit detected, rebuilding...");
                deployBuild();
            }
        } catch (err) {
            console.error("❌ Error while watching repo:", err.message);
        }
    }, interval * 1000);
}

function isDirEmpty(dirname) {
    try {
        const files = fs.readdirSync(dirname);
        return files.length === 0;
    } catch (err) {
        console.error("Error reading directory:");
        return false;
    }
}

switch (args[0]) {
    case "build":
        deployBuild();
        break;
    case "serve":
        initialServe();
        break;
    case "watch":
    default:
        initialServe();
        deployBuild();// initial build & serve
        watchRepo(60);      // then watch repo
        break;
}