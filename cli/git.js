import { execFileSync } from "node:child_process";
import { DEBUG, REPO_PATH } from "./config.js";
import { normalizeRepository } from "./repository.js";

function authenticatedArgs(args) {
    const token = process.env.GITHUB_TOKEN;
    if (!token) throw new Error("GITHUB_TOKEN is required");
    const authorization = Buffer.from(`x-access-token:${token}`).toString("base64");
    return ["-c", `http.extraHeader=Authorization: Basic ${authorization}`, ...args];
}

export function githubHttpsUrl(value) {
    const repository = normalizeRepository(value);
    if (!repository) throw new Error("GITHUB_URL must identify a GitHub owner/repository");
    return `https://github.com/${repository}.git`;
}

export function runGit(args, cwd = REPO_PATH, { authenticated = false, loud = DEBUG } = {}) {
    // Never print authenticatedArgs: it contains the short-lived HTTP auth header.
    if (DEBUG) console.log(`  $ git ${args.join(" ")}`);
    return execFileSync("git", authenticated ? authenticatedArgs(args) : args, {
        cwd,
        stdio: loud ? "inherit" : "pipe",
    });
}

export function runGitSilent(args, cwd = REPO_PATH, options) {
    try {
        return runGit(args, cwd, { ...options, loud: false }).toString().trim();
    } catch {
        return "";
    }
}
