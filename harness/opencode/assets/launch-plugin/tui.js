// The TUI half of the launch prompt's handoff: it submits the prompt the
// launcher was given once opencode knows which model it is for, opens the
// session, and says which model that is.
//
// opencode's own `--prompt` is submitted as soon as the TUI is drawn, which in
// opencode 2.4 is before the model registry holds the project's providers, so
// the prompt went to the built-in free model:
// https://github.com/anomalyco/opencode/issues/66110
// Once that is fixed, the launcher can go back to `--prompt` and this plugin
// can go.
//
// The launcher names this plugin only for a launch that has a prompt, through
// the TUI's own config layer (OPENCODE_CLI_CONFIG_CONTENT), and puts the
// prompt in DISCOBOX_OPENCODE_LAUNCH/prompt. The server half (server.js) puts
// `ready` beside it when the registry has loaded.
//
// The model is the TUI's own choice, not the server's default: the TUI ranks
// the agent's model, then the config's, then the newest `/models` choice in
// its state, which the server does not read.

import { readFileSync, renameSync, rmSync, existsSync } from "node:fs";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";

// How long to wait for the registry before submitting anyway, on whatever the
// TUI has chosen by then: a prompt sent late on a fallback model is better
// than one never sent.
const READY_TIMEOUT_MS = 60_000;
const POLL_MS = 100;

const TITLE = "Discobox";

export default {
  id: "discobox-launch",
  setup: async (api) => {
    const dir = process.env.DISCOBOX_OPENCODE_LAUNCH;
    if (!dir) return;
    // Taken once, by renaming it: a reload, or a TUI the agent starts inside
    // the box with the variable inherited, finds nothing to send. The text
    // stays in the directory until it has been sent.
    const kept = join(dir, "sending");
    let text;
    try {
      renameSync(join(dir, "prompt"), kept);
      text = readFileSync(kept, "utf8");
    } catch {
      return; // not this launch's, or already taken
    }

    // Not awaited: the TUI draws once setup returns.
    (async () => {
      const deadline = Date.now() + READY_TIMEOUT_MS;
      while (!existsSync(join(dir, "ready")) && Date.now() < deadline) {
        await sleep(POLL_MS);
      }
      await syncModels(api);

      const choice = api.ui.model.current();
      const session = await api.client.session.create(
        choice ? { model: { providerID: choice.providerID, id: choice.modelID, variant: choice.variant } } : {},
      );
      // Open it only while nobody has gone elsewhere in the meantime; the
      // toast offers it otherwise.
      const opened = api.ui.router.current()?.type === "home";
      if (opened) api.ui.router.navigate({ type: "session", sessionID: session.id });
      await api.client.session.prompt({ sessionID: session.id, text, delivery: "steer" });
      // Sent: from here on nothing may reach the failure dialog below, which
      // would ask for the prompt to be sent again.
      try {
        rmSync(dir, { recursive: true, force: true });
        const model = session.model ?? (choice && { providerID: choice.providerID, id: choice.modelID });
        api.ui.toast.show({
          title: TITLE,
          message: model ? `Sent the prompt to ${model.providerID}/${model.id}` : "Sent the prompt",
          variant: "info",
          duration: 10_000,
          ...(opened ? {} : { sessionID: session.id }),
        });
      } catch {
        // The transcript still shows the prompt and the model each reply is from.
      }
    })().catch((err) => {
      // With --prompt, a failed submit left the text in the input. Here it is
      // shown until dismissed, and kept on disk, so it can be sent by hand.
      try {
        api.ui.dialog.alert({
          title: `${TITLE}: could not send the prompt`,
          message: `${err?.message ?? err}\n\nThe prompt, also kept in ${kept}:\n\n${text}`,
        });
      } catch {
        // Nothing left to tell the TUI with; the prompt is still on disk.
      }
    });
  },
};

// syncModels brings the TUI's copy of the location's config, agents,
// providers and models up to the registry the server has just loaded, so the
// model the TUI chooses is chosen from them.
async function syncModels(api) {
  const location = api.data.location;
  location.invalidate();
  await location.sync();
  await Promise.all([location.agent.sync(), location.provider.sync(), location.model.sync()]);
}
