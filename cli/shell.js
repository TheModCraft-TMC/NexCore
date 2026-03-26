import { execSync } from "child_process";
import fs from "fs";
import { REPO_PATH, DEBUG } from "./config.js";
import { debug, warn } from "./ui.js";

// ─── Shell ────────────────────────────────────────────────────────────────────
export function run(cmd, cwd=REPO_PATH) {
    debug(`$ ${cmd}`);
    execSync(cmd, { stdio: DEBUG?"inherit":"pipe", cwd });
}
export function runLoud(cmd, cwd=REPO_PATH) { execSync(cmd, { stdio:"inherit", cwd }); }
export function runSilent(cmd, cwd=REPO_PATH) {
    try { return execSync(cmd, { stdio:"pipe", cwd }).toString().trim(); } catch { return ""; }
}
export const exists  = p => fs.existsSync(p);
export const readRaw = p => { try { return fs.readFileSync(p,"utf-8"); } catch { return ""; } };
export function loadJSON(f, def={}) {
    try { return exists(f) ? JSON.parse(fs.readFileSync(f,"utf-8")) : def; }
    catch(e) { warn(`Failed to parse ${f}: ${e.message}`); return def; }
}
export function saveJSON(f, d) { fs.writeFileSync(f, JSON.stringify(d,null,2)); }
