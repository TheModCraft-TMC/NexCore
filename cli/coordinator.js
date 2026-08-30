import { warn } from "./ui.js";

export function createDeployCoordinator(deploy) {
    let running = false;
    let pending = null;
    let currentRun = Promise.resolve();

    function request(trigger) {
        if (running) {
            // If a webhook beat the startup deployment by a few milliseconds,
            // that deployment already pulls the latest revision.
            if (trigger.reason === "startup") return currentRun;
            pending = trigger;
            const label = trigger.delivery || trigger.reason || trigger.id || "";
            warn(`Deploy already running; queued latest event ${label}`.trim());
            return currentRun;
        }

        pending = trigger;
        running = true;
        currentRun = (async () => {
            while (pending) {
                const current = pending;
                pending = null;
                await deploy(current);
            }
        })().finally(() => {
            running = false;
        });
        return currentRun;
    }

    return { request };
}
