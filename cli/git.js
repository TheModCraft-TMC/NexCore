import { execFileSync } from "node:child_process";
import { DEBUG, GITHUB_TOKEN, REPO_PATH } from "./config.js";
import { normalizeRepository } from "./repository.js";

// The auth header goes through git's environment config instead of argv, so it
// never shows up in /proc/<pid>/cmdline or process listings.
function authenticatedEnv() {
    if (!GITHUB_TOKEN) throw new Error("GITHUB_TOKEN is required");
    const authorization = Buffer.from(`x-access-token:${GITHUB_TOKEN}`).toString("base64");
    return {
        ...process.env,
        GIT_CONFIG_COUNT: "1",
        GIT_CONFIG_KEY_0: "http.extraHeader",
        GIT_CONFIG_VALUE_0: `Authorization: Basic ${authorization}`,
        GIT_TERMINAL_PROMPT: "0",
    };
}

export function githubHttpsUrl(value) {
    const repository = normalizeRepository(value);
    if (!repository) throw new Error("GITHUB_URL must identify a GitHub owner/repository");
    return `https://github.com/${repository}.git`;
}

export function runGit(args, cwd = REPO_PATH, { authenticated = false, loud = DEBUG } = {}) {
    if (DEBUG) console.log(`  $ git ${args.join(" ")}`);
    return execFileSync("git", args, {
        cwd,
        stdio: loud ? "inherit" : "pipe",
        env: authenticated ? authenticatedEnv() : process.env,
    });
}

export function runGitSilent(args, cwd = REPO_PATH, options) {
    try {
        return runGit(args, cwd, { ...options, loud: false }).toString().trim();
    } catch {
        return "";
    }
}
