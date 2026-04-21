import { NO_COLOR, DEBUG, state } from "./config.js";

// ─── ANSI Colors (Unified) ────────────────────────────────────────────────────
const ESC = "\x1b";
export const c = NO_COLOR
    ? new Proxy({}, { get: () => "" })
    : {
        reset:    `${ESC}[0m`,  bold:     `${ESC}[1m`,   dim:      `${ESC}[2m`,
        red:      `${ESC}[31m`, green:    `${ESC}[32m`,  yellow:   `${ESC}[33m`,
        blue:     `${ESC}[34m`, magenta:  `${ESC}[35m`,  cyan:     `${ESC}[36m`,
        white:    `${ESC}[37m`, gray:     `${ESC}[90m`,
        bRed:     `${ESC}[91m`, bGreen:   `${ESC}[92m`,  bYellow:  `${ESC}[93m`,
        bBlue:    `${ESC}[94m`, bMagenta: `${ESC}[95m`,  bCyan:    `${ESC}[96m`,
        bWhite:   `${ESC}[97m`,
    };

// ─── Box drawing ──────────────────────────────────────────────────────────────
const B = { tl:"╭",tr:"╮",bl:"╰",br:"╯",h:"─",v:"│",ml:"├",mr:"┤" };
const stripAnsi = s => String(s).replace(/\x1b\[[0-9;]*m/g, "");
const plainLen  = s => stripAnsi(s).length;
const termW     = () => Math.min(process.stdout.columns || 80, 76);

function padEnd(s, n) {
    const d = n - plainLen(s); return d > 0 ? s + " ".repeat(d) : s;
}
function center(s, w) {
    const p = w - plainLen(s), l = Math.floor(p/2), r = p - l;
    return " ".repeat(Math.max(0,l)) + s + " ".repeat(Math.max(0,r));
}
export function box(lines, { title="", color=c.blue, width=termW(), pad=1 }={}) {
    const inner = width - 2, p = " ".repeat(pad);
    const tf  = title ? ` ${c.bold}${title}${c.reset}${color} ` : "";
    const tl  = plainLen(tf), ld = Math.floor((inner-tl)/2), rd = inner-tl-ld;
    const top = B.h.repeat(Math.max(0,ld)) + tf + B.h.repeat(Math.max(0,rd));
    const out = [`${color}${B.tl}${top}${B.tr}${c.reset}`];
    for (const l of lines) {
        const fill = inner - pad*2 - plainLen(l);
        out.push(`${color}${B.v}${c.reset}${p}${l}${" ".repeat(Math.max(0,fill))}${p}${color}${B.v}${c.reset}`);
    }
    out.push(`${color}${B.bl}${B.h.repeat(inner)}${B.br}${c.reset}`);
    return out.join("\n");
}

// ─── Spinner ──────────────────────────────────────────────────────────────────
const FRAMES = ["⠋","⠙","⠹","⠸","⠼","⠴","⠦","⠧","⠇","⠏"];
export function spinner(label) {
    if (!process.stdout.isTTY || NO_COLOR) {
        process.stdout.write(`  … ${label}\n`);
        return { update(){}, stop(ok=true, msg="") { console.log(`  ${ok?"✓":"✗"} ${msg||label}`); }};
    }
    let i = 0, lbl = label;
    const iv = setInterval(() =>
        process.stdout.write(`\r  ${c.cyan}${FRAMES[i++%FRAMES.length]}${c.reset} ${c.dim}${lbl}${c.reset}   `), 80);
    return {
        update(s) { lbl = s; },
        stop(ok=true, msg="") {
            clearInterval(iv);
            const icon = ok ? `${c.bGreen}✓${c.reset}` : `${c.bRed}✗${c.reset}`;
            const text = ok ? `${c.white}${msg||lbl}${c.reset}` : `${c.bRed}${msg||lbl}${c.reset}`;
            process.stdout.write(`\r  ${icon} ${text}                              \n`);
        }
    };
}

// ─── Section / Log ────────────────────────────────────────────────────────────
export function section(icon, title, color=c.bCyan) {
    console.log();
    console.log(`${color}${c.bold}  ${icon}  ${title}${c.reset}`);
    console.log(`${c.gray}  ${"─".repeat(Math.min(termW()-6,58))}${c.reset}`);
}
export const log   = (...a) => console.log("  ", ...a);
export const debug = (...a) => DEBUG && console.log(`  ${c.magenta}◆${c.reset}  ${c.dim}`, ...a, c.reset);
export const warn  = (...a) => console.log(`  ${c.yellow}▲${c.reset}  ${c.yellow}`, ...a, c.reset);
export const fail  = (msg, code=1) => {
    console.log();
    console.log(box([`${c.bRed}${msg}${c.reset}`], { title:"FATAL", color:c.red, width:termW() }));
    console.log();
    process.exit(code);
};

export const elapsed = (t=state.deployStart) => { const ms=Date.now()-t; return ms<1000?`${ms}ms`:`${(ms/1000).toFixed(1)}s`; };
export const ts      = () => new Date().toLocaleTimeString("en-US",{ hour12:false });
