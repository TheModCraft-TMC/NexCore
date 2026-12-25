import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { resolveServerCommand } from "../server.js";

test("npx commands run local binaries and never install from the registry", t => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "nexcore-bin-"));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    fs.mkdirSync(path.join(root, "node_modules", ".bin"), { recursive: true });
    fs.writeFileSync(path.join(root, "node_modules", ".bin", "next"), "");

    assert.deepEqual(resolveServerCommand(root, "npx", ["next", "start", "-p", "3000"]), {
        cmd: path.join(root, "node_modules", ".bin", "next"), args: ["start", "-p", "3000"],
    });
    assert.deepEqual(resolveServerCommand(root, "npx", ["remix-serve", "x"]), {
        cmd: "npx", args: ["--no-install", "remix-serve", "x"],
    });
    assert.deepEqual(resolveServerCommand(root, "node", ["server.js"]), { cmd: "node", args: ["server.js"] });
});
