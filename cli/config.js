// ─── Configuration ────────────────────────────────────────────────────────────
export const REPO_PATH            = "/app/repo";
export const PRESETS_DIR          = "/app/presets";
export const OUTPUT_DIR           = process.env.OUTPUT_DIR      || "/usr/share/nginx/html";
export const GITHUB_BRANCH        = process.env.GITHUB_BRANCH   || "main";
export const WATCH_INTERVAL       = parseInt(process.env.WATCH_INTERVAL  || "60", 10);
export const DEBUG                = process.env.DEBUG            === "true";
export const PUSH_TURBO_CONFIG    = process.env.PUSH_TURBO_CONFIG    !== "false";
export const COMMIT_TURBO_CHANGES = process.env.COMMIT_TURBO_CHANGES !== "false";
export const NO_COLOR             = process.env.NO_COLOR === "false" || !process.stdout.isTTY;
export const FRAMEWORK_PORT       = parseInt(process.env.FRAMEWORK_PORT || "3000", 10);

// ─── Shared mutable state ────────────────────────────────────────────────────
export const state = {
    nginxProcess:     null,
    frameworkProcess: null,
    deployStart:      Date.now(),
};
