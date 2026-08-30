import assert from "node:assert/strict";
import { createHmac } from "node:crypto";
import test from "node:test";
import { createMasterServer, verifyGitHubSignature } from "../master.js";

const token = "instance-secret";
const webhookSecret = "webhook-secret";

function signature(body) {
    return `sha256=${createHmac("sha256", webhookSecret).update(body).digest("hex")}`;
}

async function listen(server) {
    await new Promise((resolve, reject) => {
        server.once("error", reject);
        server.listen(0, "127.0.0.1", resolve);
    });
    return `http://127.0.0.1:${server.address().port}`;
}

async function close(server) {
    await new Promise(resolve => server.close(resolve));
}

async function readDeployEvent(response) {
    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    let content = "";
    while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        content += decoder.decode(value, { stream: true });
        const deployStart = content.indexOf("event: deploy");
        if (deployStart !== -1 && content.indexOf("\n\n", deployStart) !== -1) break;
    }
    const dataLine = content.split("\n").find(line => line.startsWith("data: "));
    await reader.cancel();
    return dataLine ? JSON.parse(dataLine.slice(6)) : null;
}

test("matches GitHub's published HMAC-SHA256 test vector", () => {
    const body = Buffer.from("Hello, World!");
    const expected = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17";
    assert.equal(verifyGitHubSignature(body, expected, "It's a Secret to Everybody"), true);
    assert.equal(verifyGitHubSignature(body, "sha256=wrong", "It's a Secret to Everybody"), false);
});

test("authenticates instances and routes a signed push to matching subscribers", async t => {
    const server = createMasterServer({ token, webhookSecret, heartbeatMs: 60_000, logger: {} });
    const baseUrl = await listen(server);
    t.after(() => close(server));

    const unauthorized = await fetch(`${baseUrl}/events?repository=owner/repo&branch=main`);
    assert.equal(unauthorized.status, 401);

    const controller = new AbortController();
    t.after(() => controller.abort());
    const eventResponse = await fetch(`${baseUrl}/events?repository=owner/repo&branch=main`, {
        headers: { authorization: `Bearer ${token}` },
        signal: controller.signal,
    });
    assert.equal(eventResponse.status, 200);

    const payload = JSON.stringify({
        ref: "refs/heads/main",
        after: "abc123",
        repository: { full_name: "Owner/Repo" },
        head_commit: { message: "ship it" },
    });
    const webhookResponse = await fetch(`${baseUrl}/webhooks/github`, {
        method: "POST",
        headers: {
            "content-type": "application/json",
            "x-github-event": "push",
            "x-github-delivery": "delivery-1",
            "x-hub-signature-256": signature(payload),
        },
        body: payload,
    });
    assert.equal(webhookResponse.status, 202);
    assert.deepEqual(await webhookResponse.json(), { accepted: true, notified: 1, eventId: 1 });

    const event = await readDeployEvent(eventResponse);
    assert.equal(event.repository, "owner/repo");
    assert.equal(event.branch, "main");
    assert.equal(event.commit, "abc123");
});

test("rejects invalid signatures and deduplicates GitHub delivery IDs", async t => {
    const server = createMasterServer({ token, webhookSecret, logger: {} });
    const baseUrl = await listen(server);
    t.after(() => close(server));

    const payload = JSON.stringify({
        ref: "refs/heads/main",
        repository: { full_name: "owner/repo" },
        head_commit: { message: "ship it" },
    });
    const headers = {
        "x-github-event": "push",
        "x-github-delivery": "same-delivery",
        "x-hub-signature-256": signature(payload),
    };

    const invalid = await fetch(`${baseUrl}/webhook`, {
        method: "POST",
        headers: { ...headers, "x-hub-signature-256": "sha256=invalid" },
        body: payload,
    });
    assert.equal(invalid.status, 401);

    const first = await fetch(`${baseUrl}/webhook`, { method: "POST", headers, body: payload });
    const duplicate = await fetch(`${baseUrl}/webhook`, { method: "POST", headers, body: payload });
    assert.equal((await first.json()).duplicate, undefined);
    assert.deepEqual(await duplicate.json(), { accepted: true, duplicate: true, notified: 0 });
});
