import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { resetOutputDirectory } from "../deploy.js";

test("refuses broad or relative output directories", () => {
    assert.throws(() => resetOutputDirectory("/"), /unsafe OUTPUT_DIR/);
    assert.throws(() => resetOutputDirectory("/tmp"), /unsafe OUTPUT_DIR/);
    assert.throws(() => resetOutputDirectory("relative/output"), /unsafe OUTPUT_DIR/);
});

test("clears only the contents of a dedicated output directory", t => {
    const parent = fs.mkdtempSync(path.join(os.tmpdir(), "nexcore-output-"));
    const output = path.join(parent, "site");
    t.after(() => fs.rmSync(parent, { recursive: true, force: true }));
    fs.mkdirSync(path.join(output, "nested"), { recursive: true });
    fs.writeFileSync(path.join(output, "nested", "old.html"), "old");

    assert.equal(resetOutputDirectory(output), output);
    assert.deepEqual(fs.readdirSync(output), []);
    assert.equal(fs.existsSync(parent), true);
});
