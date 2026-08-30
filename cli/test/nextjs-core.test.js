import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { detectNextBuildDir, server, sync } from "../../presets/nextjs/core.js";

test("uses the normal Next.js output without patching project config", t => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "nexcore-next-"));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    fs.mkdirSync(path.join(root, ".next", "static"), { recursive: true });
    fs.writeFileSync(path.join(root, ".next", "BUILD_ID"), "build");

    assert.equal(detectNextBuildDir(root), ".next");
    assert.deepEqual(sync.paths(root), [
        { src: "public", dest: "." },
        { src: ".next/static", dest: "_next/static" },
    ]);
    assert.equal(server.cmd(root, 3000).cmd, "npx");
});

test("detects custom standalone Next.js output directories", t => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "nexcore-next-"));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    fs.mkdirSync(path.join(root, "custom-build", "standalone"), { recursive: true });
    fs.writeFileSync(path.join(root, "custom-build", "standalone", "server.js"), "");

    assert.equal(detectNextBuildDir(root), "custom-build");
    assert.deepEqual(server.cmd(root, 4000), {
        cmd: "node",
        args: ["custom-build/standalone/server.js"],
        env: { PORT: "4000" },
    });
});
