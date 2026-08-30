import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { checkRepositoryForUpdate, resolveDeployMode } from "../polling.js";

function git(args, cwd) {
    return execFileSync("git", args, { cwd, stdio: "pipe" }).toString().trim();
}

test("selects legacy polling unless a master is configured", () => {
    assert.equal(resolveDeployMode("auto", ""), "poll");
    assert.equal(resolveDeployMode("auto", "https://master.example"), "master");
    assert.equal(resolveDeployMode("poll", "https://master.example"), "poll");
    assert.equal(resolveDeployMode("master", ""), "master");
    assert.throws(() => resolveDeployMode("invalid", ""), /Invalid DEPLOY_MODE/);
});

test("legacy polling detects a new remote Git revision", t => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "nexcore-polling-"));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    const remote = path.join(root, "remote.git");
    const source = path.join(root, "source");
    const runner = path.join(root, "runner");

    git(["init", "--bare", remote], root);
    git(["clone", remote, source], root);
    git(["config", "user.name", "NexCore Test"], source);
    git(["config", "user.email", "test@nexcore.local"], source);
    fs.writeFileSync(path.join(source, "app.txt"), "v1\n");
    git(["add", "app.txt"], source);
    git(["commit", "-m", "initial"], source);
    git(["branch", "-M", "main"], source);
    git(["push", "-u", "origin", "main"], source);
    git(["symbolic-ref", "HEAD", "refs/heads/main"], remote);
    git(["clone", "--branch", "main", remote, runner], root);

    assert.equal(checkRepositoryForUpdate({ repoPath: runner, branch: "main", authenticated: false }).changed, false);

    fs.writeFileSync(path.join(source, "app.txt"), "v2\n");
    git(["add", "app.txt"], source);
    git(["commit", "-m", "update"], source);
    const expected = git(["rev-parse", "HEAD"], source);
    git(["push", "origin", "main"], source);

    const update = checkRepositoryForUpdate({ repoPath: runner, branch: "main", authenticated: false });
    assert.equal(update.changed, true);
    assert.equal(update.remote, expected);
    assert.notEqual(update.local, update.remote);
});
