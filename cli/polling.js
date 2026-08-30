import { setTimeout as delay } from "node:timers/promises";
import { GITHUB_BRANCH, REPO_PATH, WATCH_INTERVAL } from "./config.js";
import { runGit } from "./git.js";
import { warn } from "./ui.js";

export function resolveDeployMode(mode, masterUrl) {
    if (mode === "auto") return masterUrl ? "master" : "poll";
    if (mode === "master" || mode === "poll") return mode;
    throw new Error(`Invalid DEPLOY_MODE: ${mode}. Expected auto, master, or poll.`);
}

function revision(ref, repoPath) {
    return runGit(["rev-parse", ref], repoPath, { loud: false }).toString().trim();
}

export function checkRepositoryForUpdate({
    repoPath = REPO_PATH,
    branch = GITHUB_BRANCH,
    authenticated = true,
} = {}) {
    runGit(["fetch", "origin", branch, "--prune"], repoPath, { authenticated, loud: false });
    const local = revision("HEAD", repoPath);
    const remote = revision(`origin/${branch}`, repoPath);
    return { changed: local !== remote, local, remote };
}

export async function watchLegacyPolling(onDeploy, {
    intervalSeconds = WATCH_INTERVAL,
    signal,
    checkForUpdate = checkRepositoryForUpdate,
} = {}) {
    if (!Number.isFinite(intervalSeconds) || intervalSeconds <= 0) {
        throw new Error("WATCH_INTERVAL must be a positive number");
    }

    while (!signal?.aborted) {
        await delay(intervalSeconds * 1000, undefined, { signal }).catch(() => {});
        if (signal?.aborted) return;

        let update;
        try {
            update = checkForUpdate();
        } catch (error) {
            warn(`Legacy repository check failed: ${error.message}`);
            continue;
        }
        if (update.changed) {
            await onDeploy({
                reason: "poll",
                commit: update.remote,
                previousCommit: update.local,
            });
        }
    }
}
