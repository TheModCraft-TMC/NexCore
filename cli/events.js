import { setTimeout as delay } from "node:timers/promises";
import { GITHUB_BRANCH, GITHUB_REPOSITORY, GITHUB_URL, MASTER_TOKEN, MASTER_URL } from "./config.js";
import { normalizeRepository } from "./repository.js";
import { warn } from "./ui.js";

export function eventStreamUrl(masterUrl, repository, branch, path = "events") {
    const base = masterUrl.endsWith("/") ? masterUrl : `${masterUrl}/`;
    const url = new URL(path, base);
    url.searchParams.set("repository", repository);
    url.searchParams.set("branch", branch);
    return url;
}

export async function consumeEventStream(body, onEvent, eventType = "deploy") {
    const decoder = new TextDecoder();
    let buffer = "";
    let event = {};

    function consumeLine(line) {
        if (line === "") {
            if (event.event === eventType && event.data) {
                const data = JSON.parse(event.data);
                onEvent({ ...data, id: event.id ? Number(event.id) : data.id });
            }
            event = {};
            return;
        }
        if (line.startsWith(":")) return;
        const separator = line.indexOf(":");
        const field = separator === -1 ? line : line.slice(0, separator);
        let value = separator === -1 ? "" : line.slice(separator + 1);
        if (value.startsWith(" ")) value = value.slice(1);
        if (field === "data") event.data = event.data ? `${event.data}\n${value}` : value;
        else if (field === "event" || field === "id") event[field] = value;
    }

    for await (const chunk of body) {
        buffer += decoder.decode(chunk, { stream: true }).replace(/\r\n/g, "\n");
        let newline;
        while ((newline = buffer.indexOf("\n")) !== -1) {
            consumeLine(buffer.slice(0, newline).replace(/\r$/, ""));
            buffer = buffer.slice(newline + 1);
        }
    }
    buffer += decoder.decode();
    if (buffer) consumeLine(buffer);
}

export async function watchDeployEvents(onDeploy, {
    masterUrl = MASTER_URL,
    token = MASTER_TOKEN,
    githubUrl = GITHUB_URL,
    repository = GITHUB_REPOSITORY,
    branch = GITHUB_BRANCH,
    signal,
    fetchImpl = fetch,
    onConnected = () => {},
    path = "events",
    eventType = "deploy",
} = {}) {
    const repositoryName = normalizeRepository(repository || githubUrl);
    if (!masterUrl) throw new Error("MASTER_URL is required in watch mode");
    if (!token) throw new Error("MASTER_TOKEN is required in watch mode");
    if (!repositoryName) throw new Error("GITHUB_REPOSITORY or a supported GITHUB_URL is required");

    const url = eventStreamUrl(masterUrl, repositoryName, branch, path);
    let lastEventId = "";
    let backoffMs = 1_000;

    while (!signal?.aborted) {
        try {
            const headers = { accept: "text/event-stream", authorization: `Bearer ${token}` };
            if (lastEventId) headers["last-event-id"] = lastEventId;
            const response = await fetchImpl(url, { headers, signal });

            if (response.status === 401 || response.status === 403) {
                throw Object.assign(new Error("master rejected MASTER_TOKEN"), { fatal: true });
            }
            if (!response.ok || !response.body) {
                throw new Error(`master returned HTTP ${response.status}`);
            }

            console.log(`  ✓ Connected to deployment master for ${repositoryName}@${branch}`);
            onConnected();
            backoffMs = 1_000;
            await consumeEventStream(response.body, event => {
                lastEventId = String(event.id);
                onDeploy(event);
            }, eventType);
            if (!signal?.aborted) throw new Error("master closed the event stream");
        } catch (error) {
            if (signal?.aborted || error.name === "AbortError") return;
            if (error.fatal) throw error;
            warn(`${error.message}; reconnecting in ${Math.round(backoffMs / 1000)}s`);
            await delay(backoffMs, undefined, { signal }).catch(() => {});
            backoffMs = Math.min(backoffMs * 2, 30_000);
        }
    }
}
