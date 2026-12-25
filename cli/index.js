#!/usr/bin/env node
import { DEPLOY_MODE, MASTER_URL, REPO_PATH, state } from "./config.js";
import { fail, warn } from "./ui.js";
import { exists } from "./shell.js";
import { detectFramework, resolveFramework } from "./frameworks.js";
import { pushPreset } from "./preset.js";
import { cloneOrPull, installDeps, build, copyStaticOutput } from "./deploy.js";
import { startFrameworkServer, restartNginx } from "./server.js";
import { createDeployCoordinator } from "./coordinator.js";
import { watchDeployEvents } from "./events.js";
import { startMaster } from "./master.js";
import { resolveDeployMode, watchLegacyPolling } from "./polling.js";

// ─── Deploy Pipeline ──────────────────────────────────────────────────────────
async function deploy() {
    state.deployStart = Date.now();

    cloneOrPull();
    process.chdir(REPO_PATH);

    let fw = detectFramework();
    if (!fw) fail("No framework detected");

    pushPreset(fw);
    // Keep the original detection result if opt-in legacy preset patching adds
    // or adjusts a framework configuration file.

    // Load core.js for this framework — owns sync, server, cache, routes
    fw = await resolveFramework(fw);
    if (!fw) fail(`No core.js found for framework: ${fw?.id}`);

    const pm = exists(`${REPO_PATH}/pnpm-lock.yaml`) ? "pnpm"
             : exists(`${REPO_PATH}/yarn.lock`)       ? "yarn"
             : "npm";

    installDeps(pm);
    build(pm);

    // Sync static files + bust SSR cache from previous deploy
    copyStaticOutput(fw);

    // Start framework server then NGINX — Lua handles SSR caching inline
    await startFrameworkServer(fw);
    await restartNginx(fw);
}

// ─── Entry ────────────────────────────────────────────────────────────────────
const command = process.argv[2] || "watch";

if (command === "master") {
    try { await startMaster(); }
    catch (error) { fail(error.message); }
} else if (command === "build") {
    await deploy();
} else if (command === "watch") {
    const coordinator = createDeployCoordinator(deploy);
    let mode;
    try { mode = resolveDeployMode(DEPLOY_MODE, MASTER_URL); }
    catch (error) { fail(error.message); }

    if (mode === "master") {
        let connectedResolve;
        let connectedReject;
        const connected = new Promise((resolve, reject) => {
            connectedResolve = resolve;
            connectedReject = reject;
        });
        const watcher = watchDeployEvents(
            event => void coordinator.request(event),
            { onConnected: connectedResolve },
        ).then(() => null, error => {
            connectedReject(error);
            return error;
        });

        try { await connected; }
        catch (error) { fail(error.message); }
        await coordinator.request({ reason: "startup" });
        const watcherError = await watcher;
        if (watcherError) fail(watcherError.message);
    } else {
        warn("Using legacy Git polling; set MASTER_URL to migrate this instance to webhook events");
        await coordinator.request({ reason: "startup" });
        try {
            await watchLegacyPolling(event => coordinator.request(event));
        } catch (error) {
            fail(error.message);
        }
    }
} else {
    fail(`Unknown command: ${command}. Expected master, watch, or build. Replicas run the Go binary: nexcore replica.`);
}
