import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { mergeConfigFile } from "../preset.js";

test("legacy config patching is idempotent", t => {
    const directory = fs.mkdtempSync(path.join(os.tmpdir(), "nexcore-preset-"));
    t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
    const preset = path.join(directory, "next.config.preset.js");
    const config = path.join(directory, "next.config.js");
    fs.writeFileSync(preset, "export default {};\n");
    fs.writeFileSync(config, [
        "const nextConfig = {",
        "    distDir: 'dist',",
        "    output: \"standalone\",",
        "};",
        "export default nextConfig;",
        "",
    ].join("\n"));

    assert.equal(mergeConfigFile(preset, config), false);
    assert.equal(mergeConfigFile(preset, config), false);
    assert.equal((fs.readFileSync(config, "utf8").match(/distDir/g) || []).length, 1);
    assert.equal((fs.readFileSync(config, "utf8").match(/output/g) || []).length, 1);
});

test("legacy config patching never duplicates expression-valued properties", t => {
    const directory = fs.mkdtempSync(path.join(os.tmpdir(), "nexcore-preset-"));
    t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
    const preset = path.join(directory, "next.config.preset.js");
    const config = path.join(directory, "next.config.js");
    fs.writeFileSync(preset, "export default {};\n");
    fs.writeFileSync(config, [
        "const nextConfig = {",
        "    distDir: process.env.NEXT_DIST_DIR,",
        "    output: process.env.NEXT_OUTPUT,",
        "};",
        "export default nextConfig;",
        "",
    ].join("\n"));

    assert.equal(mergeConfigFile(preset, config), false);
    assert.equal((fs.readFileSync(config, "utf8").match(/distDir/g) || []).length, 1);
    assert.equal((fs.readFileSync(config, "utf8").match(/output/g) || []).length, 1);
});
