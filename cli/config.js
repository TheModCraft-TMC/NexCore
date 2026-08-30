// ─── Configuration ────────────────────────────────────────────────────────────
export const REPO_PATH            = "/app/repo";
export const PRESETS_DIR          = "/app/presets";
export const OUTPUT_DIR           = process.env.OUTPUT_DIR      || "/usr/share/nginx/html";
export const GITHUB_BRANCH        = process.env.GITHUB_BRANCH   || "main";
export const WATCH_INTERVAL       = parseInt(process.env.WATCH_INTERVAL || "60", 10);
export const DEPLOY_MODE          = (process.env.DEPLOY_MODE || "auto").toLowerCase();
export const DEBUG                = process.env.DEBUG            === "true";
// Project source stays read-only unless legacy preset patching is explicitly enabled.
export const PUSH_TURBO_CONFIG    = process.env.PUSH_TURBO_CONFIG === "true";
export const COMMIT_TURBO_CHANGES = process.env.COMMIT_TURBO_CHANGES !== "false";
export const NO_COLOR             = process.env.NO_COLOR !== undefined || !process.stdout.isTTY;
export const FRAMEWORK_PORT       = parseInt(process.env.FRAMEWORK_PORT || "3000", 10);
export const MASTER_URL           = process.env.MASTER_URL?.replace(/\/$/, "") || "";
export const MASTER_TOKEN         = process.env.MASTER_TOKEN || "";
export const MASTER_PORT          = parseInt(process.env.MASTER_PORT || "8080", 10);
export const WEBHOOK_SECRET       = process.env.WEBHOOK_SECRET || "";
export const WEBHOOK_MAX_BODY     = parseInt(process.env.WEBHOOK_MAX_BODY || "1048576", 10);
export const EVENT_HISTORY_SIZE   = parseInt(process.env.EVENT_HISTORY_SIZE || "1000", 10);

// ─── Shared mutable state ────────────────────────────────────────────────────
export const state = {
    nginxProcess:     null,
    frameworkProcess: null,
    deployStart:      Date.now(),
};
