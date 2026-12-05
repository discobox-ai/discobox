// The server half of the launch prompt's handoff: it says when opencode's
// model registry has loaded the configured providers and models, which the TUI
// cannot tell from its side.
//
// The launcher names this plugin only for a launch that has a prompt, and
// only through that launch's own config layer (OPENCODE_CONFIG_CONTENT), with
// the launch directory in DISCOBOX_OPENCODE_LAUNCH. A plugin is set up before
// the registry loads, since a plugin may transform providers, so the
// subscription made here is in place before the `model.updated` that ends the
// load, and cannot miss it. The TUI half (tui.js) waits for the marker this
// writes.
//
// Without the wait, opencode 2.4 submits a launch prompt on its built-in free
// model, before the registry holds the project's model:
// https://github.com/anomalyco/opencode/issues/66110

import { existsSync, writeFileSync } from "node:fs";
import { join } from "node:path";

export default {
  id: "discobox-launch",
  setup: async ({ event }) => {
    const dir = process.env.DISCOBOX_OPENCODE_LAUNCH;
    // Nothing to wait for without a launch directory. The directory, not the
    // prompt in it, because the TUI half is set up first and takes the prompt
    // at once. An opencode the agent starts inside the box inherits the
    // variable, and finds the directory too when a failed submit kept it; it
    // then marks it ready for nobody, since the TUI half's rename of the
    // prompt is what lets only one TUI send it.
    if (!dir || !existsSync(dir)) return;
    const updates = event.subscribe({ types: ["model.updated"] });
    // Not awaited: setup has to return for opencode to load the registry this
    // is waiting on.
    (async () => {
      for await (const e of updates) {
        if (e?.type !== "model.updated") continue;
        writeFileSync(join(dir, "ready"), "");
        return;
      }
    })().catch(() => {
      // The directory is gone or the bus closed: the TUI half stops waiting
      // at its own deadline.
    });
  },
};
