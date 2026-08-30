import assert from "node:assert/strict";
import test from "node:test";
import { branchFromRef, normalizeRepository } from "../repository.js";

test("normalizes supported GitHub repository formats", () => {
    assert.equal(normalizeRepository("https://github.com/Owner/Repo.git"), "owner/repo");
    assert.equal(normalizeRepository("git@github.com:Owner/Repo.git"), "owner/repo");
    assert.equal(normalizeRepository("owner/repo"), "owner/repo");
    assert.equal(normalizeRepository("not-a-repository"), "");
});

test("extracts branch names including slash-separated names", () => {
    assert.equal(branchFromRef("refs/heads/main"), "main");
    assert.equal(branchFromRef("refs/heads/release/v2"), "release/v2");
    assert.equal(branchFromRef("refs/tags/v2"), "");
});
