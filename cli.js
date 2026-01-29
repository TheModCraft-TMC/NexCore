#!/usr/bin/env node
import {execSync, spawn} from "child_process";
import fs from "fs";
import path from "path";

const args = process.argv.slice(2);
const debugMode = process.env.DEBUG || false;
const onprem = process.env.ONPREM !== "false";
const pushTurboConfig = process.env.PUSH_TURBO_CONFIG !== "false";
const commitTurboChanges = process.env.COMMIT_TURBO_CHANGES !== "false";
const unifiedOutputDir = process.env.OUTPUT_DIR || "/usr/share/nginx/html";

const REPO_PATH = "/app/repo";
const TURBOREPO_CONFIG = "turbo.json";
const CONTAINER_CONFIG_DIR = "/app/turbo-config";
let nextProcess = null;
let nginxProcess = null;

function run(cmd, options = {}) {
    console.log(`👉 Running: ${cmd}`);
    execSync(cmd, { stdio: "inherit", ...options });
}

function runSilent(cmd, options = {}) {
    return execSync(cmd, { stdio: "pipe", ...options }).toString().trim();
}

/**
 * Load JSON file safely
 */
function loadJSON(filepath, defaultValue = {}) {
    try {
        if (fs.existsSync(filepath)) {
            return JSON.parse(fs.readFileSync(filepath, "utf-8"));
        }
    } catch (err) {
        console.warn(`⚠️ Failed to parse ${filepath}:`, err.message);
    }
    return defaultValue;
}

/**
 * Save JSON file with pretty formatting
 */
function saveJSON(filepath, data) {
    fs.writeFileSync(filepath, JSON.stringify(data, null, 2));
}

/**
 * Deep merge objects
 */
function deepMerge(target, source) {
    const output = Object.assign({}, target);

    if (isObject(target) && isObject(source)) {
        Object.keys(source).forEach(key => {
            if (isObject(source[key])) {
                if (!(key in target))
                    Object.assign(output, { [key]: source[key] });
                else
                    output[key] = deepMerge(target[key], source[key]);
            } else {
                Object.assign(output, { [key]: source[key] });
            }
        });
    }

    return output;
}

function isObject(item) {
    return item && typeof item === "object" && !Array.isArray(item);
}

/**
 * Copy build outputs to unified directory
 * Handles multiple frameworks: Next.js, Vite, SvelteKit, Astro, etc.
 */
function copyBuildOutputs(buildOutputMap) {
    console.log(`\n📤 Copying build outputs to unified directory: ${unifiedOutputDir}`);

    // Clean output directory
    console.log("🧹 Cleaning output directory...");
    try {
        run(`rm -rf ${unifiedOutputDir}/*`);
        run(`mkdir -p ${unifiedOutputDir}`);
    } catch (err) {
        console.warn(`⚠️ Failed to clean output directory: ${err.message}`);
    }

    const copiedApps = [];

    for (const [appName, outputPath] of Object.entries(buildOutputMap)) {
        const fullPath = `${REPO_PATH}/${outputPath}`;

        if (!fs.existsSync(fullPath)) {
            console.warn(`⚠️ Build output not found: ${outputPath}`);
            continue;
        }

        console.log(`\n   📦 ${appName} (${outputPath})`);

        try {
            // Handle Next.js (.next directory)
            if (outputPath.includes(".next")) {
                console.log(`      → Framework: Next.js`);

                // Copy .next/static for static optimization
                if (fs.existsSync(`${fullPath}/static`)) {
                    run(`mkdir -p ${unifiedOutputDir}/_next`);
                    run(`cp -r ${fullPath}/static/* ${unifiedOutputDir}/_next/ || true`);
                    console.log(`      ✅ Copied .next/static`);
                }

                // Copy public folder if exists
                const publicPath = `${REPO_PATH}/${outputPath.replace(".next", "public")}`;
                if (fs.existsSync(publicPath)) {
                    run(`cp -r ${publicPath}/* ${unifiedOutputDir}/ || true`);
                    console.log(`      ✅ Copied public assets`);
                }
            }
            // Handle Vite/SvelteKit/Astro (dist directory)
            else if (outputPath.includes("dist")) {
                console.log(`      → Framework: Vite/Astro/SvelteKit`);

                // Copy entire dist with preserved structure
                run(`cp -r ${fullPath}/* ${unifiedOutputDir}/ || true`);
                console.log(`      ✅ Copied dist output`);
            }
            // Handle SvelteKit build directory
            else if (outputPath.includes("build")) {
                console.log(`      → Framework: SvelteKit`);

                run(`cp -r ${fullPath}/* ${unifiedOutputDir}/ || true`);
                console.log(`      ✅ Copied build output`);
            }
            // Generic copy for other frameworks
            else {
                console.log(`      → Framework: Generic`);

                run(`cp -r ${fullPath}/* ${unifiedOutputDir}/ || true`);
                console.log(`      ✅ Copied output`);
            }

            copiedApps.push(appName);
        } catch (err) {
            console.error(`      ❌ Failed to copy: ${err.message}`);
        }
    }

    console.log(`\n✅ Build outputs copied (${copiedApps.length} app${copiedApps.length !== 1 ? 's' : ''}): ${copiedApps.join(", ")}`);

    // Verify output
    const filesCount = fs.readdirSync(unifiedOutputDir).length;
    console.log(`📊 Output directory contains ${filesCount} items`);
}

/**
 * Push container turbo configs to repository
 */
function pushTurboConfigs() {
    if (!pushTurboConfig) {
        console.log("⏭️ Skipping turbo config push (PUSH_TURBO_CONFIG=false)");
        return;
    }

    if (!fs.existsSync(CONTAINER_CONFIG_DIR)) {
        console.log(`ℹ️ Container config directory not found at ${CONTAINER_CONFIG_DIR}`);
        return;
    }

    const configFiles = fs.readdirSync(CONTAINER_CONFIG_DIR)
        .filter(f => f.endsWith(".json"));

    if (configFiles.length === 0) {
        console.log("ℹ️ No config files found in container config directory");
        return;
    }

    console.log(`\n📝 Pushing ${configFiles.length} turbo config(s) to repository...`);

    let hasChanges = false;

    for (const configFile of configFiles) {
        const containerConfigPath = `${CONTAINER_CONFIG_DIR}/${configFile}`;
        const repoConfigPath = `${REPO_PATH}/${configFile}`;

        const containerConfig = loadJSON(containerConfigPath);
        const repoConfig = loadJSON(repoConfigPath);

        console.log(`\n📦 Processing: ${configFile}`);
        console.log(`   Container: ${containerConfigPath}`);
        console.log(`   Repository: ${repoConfigPath}`);

        // Merge configs (container config takes precedence for specific keys)
        const mergedConfig = deepMerge(repoConfig, containerConfig);

        // Check if anything changed
        const repoConfigStr = JSON.stringify(repoConfig, null, 2);
        const mergedConfigStr = JSON.stringify(mergedConfig, null, 2);

        if (repoConfigStr !== mergedConfigStr) {
            console.log(`   ✏️ Updating ${configFile}...`);
            saveJSON(repoConfigPath, mergedConfig);
            hasChanges = true;

            // Show what changed
            logConfigChanges(repoConfig, mergedConfig);
        } else {
            console.log(`   ✅ No changes needed`);
        }
    }

    // Commit changes if enabled
    if (hasChanges && commitTurboChanges) {
        try {
            console.log(`\n🔄 Committing turbo config changes...`);
            process.chdir(REPO_PATH);

            const gitUserEmail = runSilent("git config user.email || echo 'container@deployment.local'");
            const gitUserName = runSilent("git config user.name || echo 'Deployment Container'");

            run(`git config user.email "${gitUserEmail}"`);
            run(`git config user.name "${gitUserName}"`);
            run(`git add ${configFiles.map(f => `"${f}"`).join(" ")}`);
            run(`git commit -m "chore: update turbo configs from container [skip ci]"`);
            run("git push origin $(git rev-parse --abbrev-ref HEAD)");

            console.log("✅ Turbo configs committed and pushed");
        } catch (err) {
            if (debugMode) {
                console.error("❌ Failed to commit changes:", err.message);
            } else {
                console.warn("⚠️ Failed to commit turbo config changes (run with DEBUG=true for details)");
            }
        }
    }
}

/**
 * Log what changed in configs
 */
function logConfigChanges(original, updated) {
    function getChanges(obj1, obj2, prefix = "") {
        const changes = [];

        // Check for new/modified keys
        for (const key in obj2) {
            const path = prefix ? `${prefix}.${key}` : key;
            if (!(key in obj1)) {
                changes.push(`   ➕ Added: ${path}`);
            } else if (isObject(obj2[key]) && isObject(obj1[key])) {
                changes.push(...getChanges(obj1[key], obj2[key], path));
            } else if (JSON.stringify(obj1[key]) !== JSON.stringify(obj2[key])) {
                changes.push(`   🔄 Modified: ${path}`);
            }
        }

        return changes;
    }

    const changes = getChanges(original, updated);
    if (changes.length > 0) {
        changes.forEach(change => console.log(change));
    }
}

/**
 * Detect if repo uses Turborepo
 */
function isTurborepoMonorepo() {
    return fs.existsSync(`${REPO_PATH}/${TURBOREPO_CONFIG}`);
}

/**
 * Detect package manager based on lock files
 */
function detectPackageManager() {
    if (fs.existsSync(`${REPO_PATH}/pnpm-lock.yaml`)) return "pnpm";
    if (fs.existsSync(`${REPO_PATH}/yarn.lock`)) return "yarn";
    if (fs.existsSync(`${REPO_PATH}/package-lock.json`)) return "npm";
    console.log("⚠️ No lockfile found, defaulting to npm");
    return "npm";
}

/**
 * Get Turborepo configuration
 */
function getTurboConfig() {
    const configPath = `${REPO_PATH}/${TURBOREPO_CONFIG}`;
    if (!fs.existsSync(configPath)) {
        return null;
    }
    try {
        return JSON.parse(fs.readFileSync(configPath, "utf-8"));
    } catch (err) {
        console.error("❌ Failed to parse turbo.json:", err.message);
        return null;
    }
}

/**
 * Detect the frontend app to build
 */
function detectFrontendApp() {
    const turboConfig = getTurboConfig();

    // Get the build task from turbo.json
    if (turboConfig?.tasks?.build?.outputs) {
        // Look for frontend app in packages directory
        const packagesDir = `${REPO_PATH}/packages`;
        if (!fs.existsSync(packagesDir)) {
            console.log("ℹ️ No packages directory found, assuming single app");
            return null;
        }

        const packages = fs.readdirSync(packagesDir);

        // Look for common frontend app names
        const frontendAppPatterns = ["web", "app", "client", "frontend", "ui"];
        for (const pattern of frontendAppPatterns) {
            const app = packages.find(p => p.toLowerCase().includes(pattern));
            if (app) {
                console.log(`✅ Detected frontend app: ${app}`);
                return app;
            }
        }
    }

    return null;
}

/**
 * Get all buildable packages from turborepo monorepo
 * Returns a map of {appName: buildOutputDir}
 */
function getAllBuildableApps() {
    const outputs = {};

    if (!isTurborepoMonorepo()) {
        const singleOutputDir = detectSingleAppOutput();
        return { "app": singleOutputDir };
    }

    const packagesDir = `${REPO_PATH}/packages`;
    if (!fs.existsSync(packagesDir)) {
        console.log("ℹ️ No packages directory found");
        return outputs;
    }

    const packages = fs.readdirSync(packagesDir);

    for (const pkg of packages) {
        const pkgDir = `${packagesDir}/${pkg}`;
        const pkgJsonPath = `${pkgDir}/package.json`;

        if (!fs.existsSync(pkgJsonPath)) continue;

        try {
            const pkgJson = JSON.parse(fs.readFileSync(pkgJsonPath, "utf-8"));

            // Skip if not a buildable frontend app
            if (!pkgJson.scripts?.build) continue;

            // Skip backend services
            if (pkgJson.name?.includes("api") || pkgJson.name?.includes("server") ||
                pkgJson.name?.includes("backend") || pkgJson.name?.includes("shared")) {
                continue;
            }

            // Detect framework and output dir
            let outputDir = "dist";
            let framework = "Unknown";

            if (fs.existsSync(`${pkgDir}/next.config.js`) || fs.existsSync(`${pkgDir}/next.config.ts`)) {
                outputDir = ".next";
                framework = "Next.js";
            } else if (fs.existsSync(`${pkgDir}/vite.config.js`) || fs.existsSync(`${pkgDir}/vite.config.ts`)) {
                outputDir = "dist";
                framework = "Vite";
            } else if (fs.existsSync(`${pkgDir}/webpack.config.js`)) {
                outputDir = "dist";
                framework = "Webpack";
            } else if (fs.existsSync(`${pkgDir}/svelte.config.js`)) {
                outputDir = "build";
                framework = "SvelteKit";
            } else if (fs.existsSync(`${pkgDir}/astro.config.js`) || fs.existsSync(`${pkgDir}/astro.config.ts`)) {
                outputDir = "dist";
                framework = "Astro";
            } else if (fs.existsSync(`${pkgDir}/gatsby-config.js`)) {
                outputDir = "public";
                framework = "Gatsby";
            }

            const fullOutputPath = `packages/${pkg}/${outputDir}`;
            outputs[pkg] = fullOutputPath;

            console.log(`   ✅ ${pkg.padEnd(20)} → ${framework.padEnd(12)} (${fullOutputPath})`);
        } catch (err) {
            console.warn(`⚠️ Failed to parse package.json for ${pkg}`);
        }
    }

    return outputs;
}

/**
 * Detect output dir for single app (non-monorepo)
 */
function detectSingleAppOutput() {
    const appDir = REPO_PATH;

    if (fs.existsSync(`${appDir}/next.config.js`) || fs.existsSync(`${appDir}/next.config.ts`)) {
        return ".next";
    }
    if (fs.existsSync(`${appDir}/vite.config.js`) || fs.existsSync(`${appDir}/vite.config.ts`)) {
        return "dist";
    }
    if (fs.existsSync(`${appDir}/webpack.config.js`)) {
        return "dist";
    }
    if (fs.existsSync(`${appDir}/svelte.config.js`)) {
        return "build";
    }
    if (fs.existsSync(`${appDir}/astro.config.js`) || fs.existsSync(`${appDir}/astro.config.ts`)) {
        return "dist";
    }

    return "dist";
}

/**
 * Clone or update repository
 */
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

/**
 * Install dependencies with package manager
 */
function installDependencies(pkgManager) {
    console.log(`📦 Installing dependencies using ${pkgManager}`);
    if (!onprem) {
        run("npm config set registry https://registry.npmjs.org/");
    }

    switch (pkgManager) {
        case "pnpm":
            if (fs.existsSync(`${REPO_PATH}/package-lock.json`)) {
                run("pnpm import");
            }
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

/**
 * Build with Turborepo (monorepo)
 */
function buildWithTurbo(pkgManager) {
    console.log(`🚀 Building all apps with Turborepo using ${pkgManager}`);

    switch (pkgManager) {
        case "pnpm":
            run("pnpm turbo run build");
            break;
        case "yarn":
            run("yarn turbo run build");
            break;
        case "npm":
        default:
            run("npx turbo run build");
            break;
    }
}

/**
 * Build single Next.js/frontend app
 */
function buildSingleApp(pkgManager) {
    console.log(`🏗️ Building app using ${pkgManager}`);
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

/**
 * Deploy and serve the build
 */
function deployBuild() {
    cloneOrUpdateRepo();
    process.chdir(REPO_PATH);

    // Push turbo configs before building
    pushTurboConfigs();

    const pkgManager = detectPackageManager();
    const isTurbo = isTurborepoMonorepo();

    console.log(`\n📊 Build Configuration:`);
    console.log(`   Package Manager: ${pkgManager}`);
    console.log(`   Monorepo Type: ${isTurbo ? "Turborepo" : "Single App"}`);
    console.log(`   Output Directory: ${unifiedOutputDir}\n`);

    installDependencies(pkgManager);

    // Build with appropriate method
    if (isTurbo) {
        console.log(`\n🔍 Detected buildable apps:`);
        buildWithTurbo(pkgManager);
    } else {
        buildSingleApp(pkgManager);
    }

    // Get all build outputs
    console.log(`\n🔍 Scanning for build outputs...`);
    const buildOutputMap = getAllBuildableApps();

    if (Object.keys(buildOutputMap).length === 0) {
        console.warn("⚠️ No build outputs found");
    }

    // Copy all outputs to unified directory
    copyBuildOutputs(buildOutputMap);

    // Restart NGINX
    console.log("\n🔄 Restarting NGINX...");
    if (nginxProcess != null) {
        console.log("☠️ Stopping current NGINX process");
        try {
            nginxProcess.kill(-nginxProcess.pid, "SIGTERM");
        } catch (err) {
            console.warn(`⚠️ Failed to kill process: ${err.message}`);
        }
        nginxProcess = null;
    }

    if (nginxProcess == null) {
        try {
            console.log("🧹 Cleaning NGINX cache...");
            run("rm -rf /var/cache/nginx");

            console.log("🌐 Starting NGINX");
            nginxProcess = spawn("nginx", ["-g", "daemon off;"], {
                stdio: "inherit",
                detached: true
            });
            console.log("✅ NGINX started");
        } catch (err) {
            console.warn(`⚠️ Failed to start NGINX ${debugMode ? `${err.message}` : ""}`);
        }
    }

    console.log(`\n✅ Deployment complete! Serving from ${unifiedOutputDir}`);
}

/**
 * Initial server startup
 */
function initialServe() {
    try {
        if (isDirEmpty(REPO_PATH)) {
            console.log("🚀 Starting servers...");
            const pkgManager = detectPackageManager();

            nginxProcess = spawn("nginx", ["-g", "daemon off;"], {
                stdio: "inherit",
                detached: true
            });
        }
    } catch (e) {
        console.log("⚠️ No repo currently downloaded");
    }
}

/**
 * Watch repository for changes
 */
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

/**
 * Check if directory is empty
 */
function isDirEmpty(dirname) {
    try {
        const files = fs.readdirSync(dirname);
        return files.length === 0;
    } catch (err) {
        console.error("⚠️ Error reading directory:", err.message);
        return false;
    }
}

// Main CLI handler
const command = args[0] || "watch";

switch (command) {
    case "build":
        deployBuild();
        break;
    case "serve":
        initialServe();
        break;
    case "push-config":
        if (!fs.existsSync(REPO_PATH)) {
            console.error("❌ Repository not found at", REPO_PATH);
            process.exit(1);
        }
        process.chdir(REPO_PATH);
        pushTurboConfigs();
        console.log("✅ Turbo configs pushed");
        break;
    case "watch":
    default:
        initialServe();
        deployBuild();
        watchRepo(60);
        break;
}