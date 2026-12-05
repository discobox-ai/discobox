// Drives launch-plugin/server.js and launch-plugin/tui.js against stand-ins
// for opencode's plugin APIs and prints, as JSON, what each scenario did. Run
// by runLaunchPluginDriver in driver_test.go.
//
// The API shapes are opencode 2.4's, measured with a plugin logging what it
// was handed: the server plugin's `event.subscribe({types})` is an async
// iterable of {type, data}; the TUI plugin gets `client.session.create`
// (answering the session, with its `model` as {providerID, id, variant}),
// `client.session.prompt({sessionID, text, delivery})`, `data.location`
// (`invalidate`, `sync`, and `agent`/`model`/`provider` with `sync`),
// `ui.model.current()` ({providerID, modelID, variant}), `ui.router`
// (`current()`, `navigate({type: "session", sessionID})`) and
// `ui.toast.show({title, message, variant, duration, sessionID})` and
// `ui.dialog.alert({title, message})`.
import { mkdtempSync, writeFileSync, readFileSync, existsSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import serverPlugin from "../assets/launch-plugin/server.js";
import tuiPlugin from "../assets/launch-plugin/tui.js";

const scratch = mkdtempSync(join(tmpdir(), "opencode-launch-driver-"));

// launchDir makes a launch directory as the launcher does, holding prompt.
function launchDir(prompt) {
  const dir = mkdtempSync(join(scratch, "launch-"));
  if (prompt !== undefined) writeFileSync(join(dir, "prompt"), prompt);
  return dir;
}

async function until(check, ms = 5000) {
  const deadline = Date.now() + ms;
  while (!check() && Date.now() < deadline) await sleep(10);
  return check();
}

// tuiAPI is a TUI plugin API whose model choice moves from the TUI's fallback
// to the project's once the location data is synced, the way the TUI's does
// once its store holds the registry's models: a plugin that read the choice
// before syncing would report the fallback.
function tuiAPI({ route = "home", failPrompt = false, failToast = false } = {}) {
  const calls = [];
  let synced = false;
  const api = {
    calls,
    client: {
      session: {
        create: async (input) => {
          calls.push(["create", input]);
          return { id: "ses_launch", model: input.model };
        },
        prompt: async (input) => {
          calls.push(["prompt", input]);
          if (failPrompt) throw new Error("no route to the model");
          return { id: "msg_1", sessionID: input.sessionID };
        },
      },
    },
    data: {
      location: {
        invalidate: () => calls.push(["invalidate"]),
        sync: async () => {
          calls.push(["sync"]);
          synced = true;
        },
        agent: { sync: async () => calls.push(["sync.agent"]) },
        model: { sync: async () => calls.push(["sync.model"]) },
        provider: { sync: async () => calls.push(["sync.provider"]) },
      },
    },
    ui: {
      model: {
        current: () =>
          synced
            ? { providerID: "fakeprov", modelID: "fake-model", variant: undefined }
            : { providerID: "opencode", modelID: "big-pickle", variant: undefined },
      },
      router: {
        current: () => ({ type: route }),
        navigate: (to) => calls.push(["navigate", to]),
      },
      toast: {
        show: (toast) => {
          calls.push(["toast", toast]);
          if (failToast) throw new Error("toast moved");
        },
      },
      dialog: { alert: (alert) => calls.push(["alert", alert]) },
    },
  };
  return api;
}

const results = {};

// The server half marks the registry loaded at its first model.updated, and
// not before.
{
  const dir = launchDir();
  process.env.DISCOBOX_OPENCODE_LAUNCH = dir;
  let release;
  const gate = new Promise((resolve) => (release = resolve));
  let subscribedTypes;
  await serverPlugin.setup({
    event: {
      subscribe: (opts) => {
        subscribedTypes = opts?.types;
        return (async function* () {
          yield { type: "provider.updated", data: {} };
          await gate;
          yield { type: "model.updated", data: {} };
        })();
      },
    },
  });
  await sleep(50);
  const readyEarly = existsSync(join(dir, "ready"));
  release();
  results.serverMarksReady = {
    subscribedTypes,
    readyBeforeModelUpdated: readyEarly,
    readyAfter: await until(() => existsSync(join(dir, "ready"))),
  };
}

// The server half does nothing outside the launch that made the directory.
{
  for (const value of [undefined, join(scratch, "gone")]) {
    if (value === undefined) delete process.env.DISCOBOX_OPENCODE_LAUNCH;
    else process.env.DISCOBOX_OPENCODE_LAUNCH = value;
    let subscribed = false;
    await serverPlugin.setup({ event: { subscribe: () => ((subscribed = true), (async function* () {})()) } });
    (results.serverIdle ??= []).push(subscribed);
  }
}

// The TUI half waits for the marker, syncs, submits on the model the TUI then
// chooses, opens the session, says which model, and removes the directory.
{
  const dir = launchDir("-x fix the failing tests");
  process.env.DISCOBOX_OPENCODE_LAUNCH = dir;
  const api = tuiAPI();
  await tuiPlugin.setup(api);
  const promptTaken = !existsSync(join(dir, "prompt"));
  await sleep(300);
  const callsBeforeReady = api.calls.length;
  writeFileSync(join(dir, "ready"), "");
  await until(() => api.calls.some(([k]) => k === "toast"));
  results.tuiSubmits = {
    promptTaken,
    callsBeforeReady,
    calls: api.calls,
    dirRemoved: !existsSync(dir),
  };

  // A second load (a reload, or an opencode started inside the box) finds
  // nothing to send.
  const again = tuiAPI();
  await tuiPlugin.setup(again);
  await sleep(300);
  results.tuiTakesThePromptOnce = again.calls;
}

// Someone who has left the home screen is not moved; the toast offers the
// session instead.
{
  const dir = launchDir("hello");
  writeFileSync(join(dir, "ready"), "");
  process.env.DISCOBOX_OPENCODE_LAUNCH = dir;
  const api = tuiAPI({ route: "session" });
  await tuiPlugin.setup(api);
  await until(() => api.calls.some(([k]) => k === "toast"));
  results.tuiAwayFromHome = api.calls.filter(([k]) => k === "navigate" || k === "toast");
}

// A submit that fails is said, with the prompt, which is kept on disk.
{
  const dir = launchDir("hello");
  writeFileSync(join(dir, "ready"), "");
  process.env.DISCOBOX_OPENCODE_LAUNCH = dir;
  const api = tuiAPI({ failPrompt: true });
  await tuiPlugin.setup(api);
  await until(() => api.calls.some(([k]) => k === "alert"));
  const [, alert] = api.calls.find(([k]) => k === "alert");
  const kept = join(dir, "sending");
  results.tuiFailure = {
    title: alert.title,
    message: alert.message.replace(kept, "<kept>"),
    kept: existsSync(kept) && readFileSync(kept, "utf8"),
  };
}

// A prompt that was sent is never reported as unsent, whatever fails after.
{
  const dir = launchDir("hello");
  writeFileSync(join(dir, "ready"), "");
  process.env.DISCOBOX_OPENCODE_LAUNCH = dir;
  const api = tuiAPI({ failToast: true });
  await tuiPlugin.setup(api);
  await until(() => api.calls.some(([k]) => k === "toast"));
  await sleep(100);
  results.tuiSentThenToastFails = {
    alerted: api.calls.some(([k]) => k === "alert"),
    dirRemoved: !existsSync(dir),
  };
}

// No launch directory, no prompt.
{
  delete process.env.DISCOBOX_OPENCODE_LAUNCH;
  const api = tuiAPI();
  await tuiPlugin.setup(api);
  await sleep(200);
  results.tuiIdle = api.calls;
}

rmSync(scratch, { recursive: true, force: true });
process.stdout.write(JSON.stringify(results));
