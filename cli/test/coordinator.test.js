import assert from "node:assert/strict";
import test from "node:test";
import { createDeployCoordinator } from "../coordinator.js";

test("coalesces events received while a deploy is running", async () => {
    const calls = [];
    let releaseFirst;
    const firstBlocked = new Promise(resolve => { releaseFirst = resolve; });
    const coordinator = createDeployCoordinator(async trigger => {
        calls.push(trigger.id);
        if (trigger.id === 1) await firstBlocked;
    });

    const run = coordinator.request({ id: 1 });
    coordinator.request({ id: 2 });
    coordinator.request({ id: 3 });
    releaseFirst();
    await run;

    assert.deepEqual(calls, [1, 3]);
});

test("does not add a redundant startup deploy after an early webhook", async () => {
    const calls = [];
    let releaseEvent;
    const eventBlocked = new Promise(resolve => { releaseEvent = resolve; });
    const coordinator = createDeployCoordinator(async trigger => {
        calls.push(trigger.delivery || trigger.reason);
        await eventBlocked;
    });

    const run = coordinator.request({ delivery: "early-webhook" });
    coordinator.request({ reason: "startup" });
    releaseEvent();
    await run;

    assert.deepEqual(calls, ["early-webhook"]);
});
