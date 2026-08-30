import { createHmac, createHash, timingSafeEqual } from "node:crypto";
import { createServer } from "node:http";
import { EVENT_HISTORY_SIZE, MASTER_PORT, MASTER_TOKEN, WEBHOOK_MAX_BODY, WEBHOOK_SECRET } from "./config.js";
import { branchFromRef, normalizeRepository } from "./repository.js";

const HEARTBEAT_MS = 20_000;
const DELIVERY_TTL_MS = 24 * 60 * 60 * 1000;
const DELIVERY_CACHE_SIZE = 10_000;

function secureEqual(actual, expected) {
    const actualHash = createHash("sha256").update(actual || "").digest();
    const expectedHash = createHash("sha256").update(expected || "").digest();
    return timingSafeEqual(actualHash, expectedHash);
}

export function verifyGitHubSignature(body, signature, secret) {
    if (!signature || !secret) return false;
    const expected = `sha256=${createHmac("sha256", secret).update(body).digest("hex")}`;
    return secureEqual(signature, expected);
}

function json(res, status, value) {
    const body = JSON.stringify(value);
    res.writeHead(status, {
        "content-type": "application/json; charset=utf-8",
        "content-length": Buffer.byteLength(body),
        "cache-control": "no-store",
    });
    res.end(body);
}

function readBody(req, maxBytes) {
    return new Promise((resolve, reject) => {
        let total = 0;
        let settled = false;
        const chunks = [];

        req.on("data", chunk => {
            if (settled) return;
            total += chunk.length;
            if (total > maxBytes) {
                settled = true;
                reject(Object.assign(new Error("payload too large"), { statusCode: 413 }));
                return;
            }
            chunks.push(chunk);
        });
        req.on("end", () => {
            if (!settled) resolve(Buffer.concat(chunks));
        });
        req.on("error", error => {
            if (!settled) reject(error);
        });
    });
}

function writeEvent(res, event) {
    res.write(`id: ${event.id}\n`);
    res.write("event: deploy\n");
    res.write(`data: ${JSON.stringify(event)}\n\n`);
}

export function createMasterServer({
    token,
    webhookSecret,
    maxBodyBytes = 1_048_576,
    historySize = 1_000,
    heartbeatMs = HEARTBEAT_MS,
    logger = console,
} = {}) {
    if (!token) throw new Error("MASTER_TOKEN is required");
    if (!webhookSecret) throw new Error("WEBHOOK_SECRET is required");
    if (!Number.isSafeInteger(maxBodyBytes) || maxBodyBytes < 1) {
        throw new Error("WEBHOOK_MAX_BODY must be a positive integer");
    }
    if (!Number.isSafeInteger(historySize) || historySize < 1) {
        throw new Error("EVENT_HISTORY_SIZE must be a positive integer");
    }
    if (!Number.isSafeInteger(heartbeatMs) || heartbeatMs < 1) {
        throw new Error("heartbeatMs must be a positive integer");
    }

    const clients = new Set();
    const history = [];
    const deliveries = new Map();
    let nextEventId = 1;

    function rememberDelivery(deliveryId) {
        if (!deliveryId) return false;
        const now = Date.now();
        for (const [id, createdAt] of deliveries) {
            if (now - createdAt <= DELIVERY_TTL_MS) break;
            deliveries.delete(id);
        }
        if (deliveries.has(deliveryId)) return true;
        if (deliveries.size >= DELIVERY_CACHE_SIZE) {
            deliveries.delete(deliveries.keys().next().value);
        }
        deliveries.set(deliveryId, now);
        return false;
    }

    function broadcast(event) {
        history.push(event);
        if (history.length > historySize) history.shift();

        let notified = 0;
        for (const client of clients) {
            if (client.repository !== event.repository || client.branch !== event.branch) continue;
            try {
                writeEvent(client.res, event);
                notified += 1;
            } catch {
                clients.delete(client);
            }
        }
        return notified;
    }

    async function webhook(req, res) {
        let body;
        try {
            body = await readBody(req, maxBodyBytes);
        } catch (error) {
            json(res, error.statusCode || 400, { error: error.message });
            return;
        }

        if (!verifyGitHubSignature(body, req.headers["x-hub-signature-256"], webhookSecret)) {
            json(res, 401, { error: "invalid webhook signature" });
            return;
        }

        const githubEvent = req.headers["x-github-event"];
        if (githubEvent === "ping") {
            json(res, 200, { ok: true });
            return;
        }
        if (githubEvent !== "push") {
            json(res, 202, { accepted: false, reason: "event ignored" });
            return;
        }

        let payload;
        try {
            payload = JSON.parse(body.toString("utf8"));
        } catch {
            json(res, 400, { error: "invalid JSON payload" });
            return;
        }

        const repository = normalizeRepository(payload.repository?.full_name);
        const branch = branchFromRef(payload.ref);
        const delivery = String(req.headers["x-github-delivery"] || "");
        const skip = payload.deleted || payload.head_commit?.message?.includes("[skip nexcore]");

        if (!repository || !branch || skip) {
            json(res, 202, { accepted: false, reason: "push ignored" });
            return;
        }
        if (rememberDelivery(delivery)) {
            json(res, 202, { accepted: true, duplicate: true, notified: 0 });
            return;
        }

        const event = {
            id: nextEventId++,
            repository,
            branch,
            delivery,
            commit: payload.after || payload.head_commit?.id || "",
            timestamp: new Date().toISOString(),
        };
        const notified = broadcast(event);
        logger.info?.(`[master] push ${repository}@${branch} -> ${notified} instance(s)`);
        json(res, 202, { accepted: true, notified, eventId: event.id });
    }

    function subscribe(req, res, url) {
        const authorization = req.headers.authorization || "";
        const suppliedToken = authorization.startsWith("Bearer ") ? authorization.slice(7) : "";
        if (!secureEqual(suppliedToken, token)) {
            json(res, 401, { error: "unauthorized" });
            return;
        }

        const repository = normalizeRepository(url.searchParams.get("repository"));
        const branch = url.searchParams.get("branch")?.trim() || "";
        if (!repository || !branch) {
            json(res, 400, { error: "repository and branch are required" });
            return;
        }

        res.writeHead(200, {
            "content-type": "text/event-stream; charset=utf-8",
            "cache-control": "no-cache, no-transform",
            "connection": "keep-alive",
            "x-accel-buffering": "no",
        });
        res.write("retry: 3000\n\n");

        const client = { repository, branch, res };
        clients.add(client);

        const lastEventId = String(req.headers["last-event-id"] || "");
        if (lastEventId) {
            const lastIndex = history.findIndex(event => String(event.id) === lastEventId);
            const replay = lastIndex === -1 ? history : history.slice(lastIndex + 1);
            for (const event of replay) {
                if (event.repository === repository && event.branch === branch) {
                    writeEvent(res, event);
                }
            }
        }

        const heartbeat = setInterval(() => res.write(": keepalive\n\n"), heartbeatMs);
        heartbeat.unref?.();
        req.on("close", () => {
            clearInterval(heartbeat);
            clients.delete(client);
        });
    }

    const server = createServer((req, res) => {
        const url = new URL(req.url, "http://master.local");

        if (req.method === "GET" && url.pathname === "/health") {
            json(res, 200, { ok: true, clients: clients.size });
        } else if (req.method === "GET" && url.pathname === "/events") {
            subscribe(req, res, url);
        } else if (req.method === "POST" && (url.pathname === "/webhook" || url.pathname === "/webhooks/github")) {
            void webhook(req, res);
        } else {
            json(res, 404, { error: "not found" });
        }
    });

    server.on("close", () => {
        for (const client of clients) client.res.end();
        clients.clear();
    });

    return server;
}

export async function startMaster() {
    const server = createMasterServer({
        token: MASTER_TOKEN,
        webhookSecret: WEBHOOK_SECRET,
        maxBodyBytes: WEBHOOK_MAX_BODY,
        historySize: EVENT_HISTORY_SIZE,
    });

    await new Promise((resolve, reject) => {
        server.once("error", reject);
        server.listen(MASTER_PORT, "0.0.0.0", resolve);
    });
    console.log(`[master] listening on :${MASTER_PORT}`);
    console.log("[master] GitHub webhook: POST /webhooks/github");
    return server;
}
