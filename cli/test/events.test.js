import assert from "node:assert/strict";
import test from "node:test";
import { Readable } from "node:stream";
import { consumeEventStream, eventStreamUrl } from "../events.js";

test("builds an encoded instance subscription URL", () => {
    assert.equal(
        eventStreamUrl("https://master.example/nexcore", "owner/repo", "release/v2").href,
        "https://master.example/nexcore/events?repository=owner%2Frepo&branch=release%2Fv2",
    );
});

test("parses deploy events split across stream chunks", async () => {
    const events = [];
    const stream = Readable.from([
        "retry: 3000\r",
        "\n\r\nid: 4\r\nevent: de",
        "ploy\r\ndata: {\"repository\":\"owner/repo\",",
        "\"branch\":\"main\"}\r\n\r\n: keepalive\r\n\r\n",
    ].map(value => Buffer.from(value)));

    await consumeEventStream(stream, event => events.push(event));
    assert.deepEqual(events, [{ id: 4, repository: "owner/repo", branch: "main" }]);
});
