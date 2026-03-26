#!/usr/bin/env node
import { REPO_PATH, GITHUB_BRANCH, WATCH_INTERVAL, state } from "./config.js";
import { fail } from "./ui.js";
import { exists, runSilent } from "./shell.js";
import { detectFramework } from "./frameworks.js";
import { pushPreset } from "./preset.js";
import { cloneOrPull, installDeps, build, copyStaticOutput } from "./deploy.js";
import { startFrameworkServer, restartNginx } from "./server.js";

// ─── Deploy Pipeline ──────────────────────────────────────────────────────────
async function deploy() {
    state.deployStart = Date.now();
    cloneOrPull();
    process.chdir(REPO_PATH);
    let fw = detectFramework();
    if (!fw) fail("No framework detected");
    pushPreset(fw);
    fw = detectFramework();
    const pm = exists(`${REPO_PATH}/pnpm-lock.yaml`) ? "pnpm" : (exists(`${REPO_PATH}/yarn.lock`) ? "yarn" : "npm");
    installDeps(pm);
    build(pm);
    copyStaticOutput(fw.staticPath(REPO_PATH));
    await startFrameworkServer(fw);
    await restartNginx(fw);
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
