"use strict";
// The launch-time writers a harness's launcher runs under
// ~/.config/discobox/harness-capture.lock, before its CLI starts:
//
//   node runtime.cjs <harness> <image.json> init    (Claude Code)
//   node runtime.cjs <harness> <image.json> guard   (omp, opencode)
//
// init writes a delivered credential into Claude Code's own files. guard says
// whether the CLI's native credential store holds only what Discobox
// delivered, so the launcher may import the delivered document over it. Both
// read the sentinels the sandbox agent publishes in
// ~/.config/discobox/harness-sentinels.json. Neither reads a credential out
// of the box (ADR 26-12-18-506 §1).
const fs = require("fs"),
  path = require("path"),
  crypto = require("crypto"),
  cp = require("child_process");
// The sign-in engine owns writing a file under HOME, and which variables a
// sign-in holds back (ADR 26-12-15-359 §3).
const { safePath, atomic, withheld } = require("./signin.cjs");
// hash is a text's digest, taken of its JSON string as it always was, so the
// record init keeps of the file it wrote still matches after an upgrade.
const hash = (text) =>
  crypto.createHash("sha256").update(JSON.stringify(text)).digest("hex");
const json = (x) => JSON.stringify(x, null, 2) + "\n";
const CONTEXT = ".config/discobox/harness-sentinels.json";
// credentialPath is the credential document each native store imports.
const credentialPath = {
  omp: ".config/discobox/omp-credentials.json",
  opencode: ".config/discobox/opencode-credentials.json",
};
function read(p) {
  const f = safePath(p);
  const st = fs.statSync(f);
  if (!st.isFile() || st.size > 2 * 1024 * 1024) throw Error("file");
  return fs.readFileSync(f, "utf8");
}
function command(bin, args) {
  return cp.execFileSync(bin, args, {
    input: "",
    encoding: "utf8",
    timeout: 45000,
    maxBuffer: 2 * 1024 * 1024,
    stdio: ["pipe", "pipe", "ignore"],
  });
}
function resolveReferences(value, sentinels) {
  if (value && typeof value === "object" && !Array.isArray(value) && Object.keys(value).length === 1 && typeof value.$secret === "string") {
    const sentinel = sentinels[value.$secret];
    if (!sentinel) throw Error("missing credential binding");
    return sentinel;
  }
  if (Array.isArray(value)) return value.map(v => resolveReferences(v, sentinels));
  if (value && typeof value === "object") return Object.fromEntries(Object.entries(value).map(([k,v]) => [k,resolveReferences(v,sentinels)]));
  return value;
}
// entries are the logins of an omp or opencode credential document, or of
// its native store's export, which has the same shape.
function entries(id, doc) {
  if (id === "omp")
    return (doc.credentials || []).map((e) => ({
      provider: e.provider,
      value: e.credential || {},
    }));
  if (id === "opencode")
    return doc.map((e) => ({ provider: e.integrationID, value: e.value || {} }));
  throw Error("unsupported harness");
}
// material is where a login keeps its credential: an API key, or an OAuth
// login's access token.
const material = (e) => e.value.key || e.value.access;
// context is the agent's published sentinels, or nothing when it reads as
// anything but what the agent writes. ENOENT is an empty context.
function context() {
  let raw;
  try {
    raw = read(CONTEXT);
  } catch (err) {
    if (err.code === "ENOENT") return { sentinels: {}, knownSentinels: {} };
    return undefined;
  }
  try {
    if (Buffer.byteLength(raw) > 256 * 1024) return undefined;
    const context = JSON.parse(raw);
    const object = (x) => x && typeof x === "object" && !Array.isArray(x);
    if (!object(context)) return undefined;
    if (context.knownSentinels == null) context.knownSentinels = {};
    if (!object(context.sentinels) || !object(context.knownSentinels))
      return undefined;
    if (
      Object.keys(context.sentinels).length > 128 ||
      Object.keys(context.knownSentinels).length > 128
    )
      return undefined;
    if (Object.values(context.sentinels).some((v) => typeof v !== "string" || !v))
      return undefined;
    if (
      Object.values(context.knownSentinels).some(
        (v) =>
          !Array.isArray(v) ||
          v.length > 128 ||
          v.some((s) => typeof s !== "string" || !s),
      )
    )
      return undefined;
    return context;
  } catch {
    return undefined;
  }
}
// knownBindings maps each sentinel the box was delivered, now or earlier, to
// its variable. A value under two variables fails closed.
function knownBindings(context) {
  const known = new Map();
  const add = (name, value) => {
    if (typeof value !== "string" || !value) return;
    if (known.has(value) && known.get(value) !== name)
      throw Error("ambiguous sentinel binding");
    known.set(value, name);
  };
  for (const [name, values] of Object.entries(context.knownSentinels || {}))
    for (const value of values || []) add(name, value);
  for (const [name, value] of Object.entries(context.sentinels || {}))
    add(name, value);
  return known;
}
// opencodeHeld is where opencode-credentials sync records which credentials
// in opencode's store are the image's own, at the default XDG_STATE_HOME as
// the database's path here is at the default XDG_DATA_HOME.
const opencodeHeld = ".local/state/discobox/opencode-credentials.held";
// guard reports whether the native store holds only what Discobox delivered:
// every login in it carries, as its credential, a sentinel this box was
// delivered for a variable of that login's provider, or the very value of
// the delivered document's login for that provider. Anything else is a login
// made in the box, which an import of the delivered document would replace,
// so the launcher leaves the store alone. A store not created yet holds
// nothing to lose.
function guard(id, harness) {
  const database =
    id === "omp" ? ".omp/agent/agent.db" : ".local/share/opencode/opencode.db";
  try {
    fs.statSync(safePath(database));
  } catch (e) {
    if (e.code === "ENOENT") return true;
    throw e;
  }
  // What the store is checked against is what Discobox last put in it. For
  // opencode that is the record its sync keeps of the store's image-owned
  // credentials, after a sync that failed too, a client sign-in's entry
  // included (ADR 26-12-15-359 §3): a sign-in lives outside the delivered
  // document, so once one is signed in, or signed out, only that record still
  // says which store entries are the image's own. A box that has not synced
  // since the record was added falls back to the delivered document.
  let delivered;
  for (const source of id === "opencode" ? [opencodeHeld, credentialPath[id]] : [credentialPath[id]]) {
    try {
      delivered = read(source);
      break;
    } catch (e) {
      if (e.code !== "ENOENT") throw e;
    }
  }
  if (delivered === undefined) return false;
  const published = context();
  if (!published) return false;
  let known;
  try {
    known = knownBindings(published);
  } catch {
    return false;
  }
  const providers = Array.isArray(harness.providers) ? harness.providers : [];
  const provider = (id) => providers.find((p) => p.id === id);
  // A variable of a provider: its own, or a numbered account of it when the
  // provider takes several.
  const allowed = (spec, name) =>
    name === spec.envName ||
    (spec.multipleAccounts &&
      name.startsWith(spec.envName + "_") &&
      /^(?:[2-9]|[1-9][0-9]+)$/.test(name.slice(spec.envName.length + 1)));
  const ours = new Set();
  for (const e of entries(id, JSON.parse(delivered))) {
    const value = material(e);
    if (typeof value === "string" && value) ours.add(e.provider + "\0" + value);
  }
  const store = JSON.parse(
    id === "omp"
      ? command("omp", ["auth", "export"])
      : command("opencode", ["auth", "export", "--standalone"]),
  );
  for (const e of entries(id, store)) {
    const spec = provider(e.provider),
      value = material(e);
    if (!spec || typeof value !== "string" || !value) return false;
    // Discobox delivers none of these: an entry with one was set up in the box.
    if (e.value.env || e.value.enterpriseUrl || e.value.apiEndpoint || e.value.metadata?.enterpriseUrl)
      return false;
    const name = known.get(value);
    if (name ? !allowed(spec, name) : !ours.has(e.provider + "\0" + value))
      return false;
  }
  return true;
}
// Trust and onboarding are sandbox-local state. Merge only owned fields;
// user preferences and a newer local login remain untouched.
function initialize(id, normalizer) {
  if (id !== "claude-code") throw Error("unsupported initialization");
  let state = {};
  try { state = JSON.parse(read(".claude.json")); }
  catch (e) { if (e.code !== "ENOENT") throw e; }
  if (!state || typeof state !== "object" || Array.isArray(state)) throw Error("invalid local state");
  // Install the API-key sentinel from the context the agent publishes,
  // preserving a newer local login.
  let context = {};
  try { context = JSON.parse(read(CONTEXT)); }
  catch(e) { if(e.code !== "ENOENT") throw e; }
  // A variable a client sign-in holds, or displaces, is the sign-in writer's
  // (signin.cjs, ADR 26-12-15-359 §3), which runs first.
  const key = withheld(context, "ANTHROPIC_API_KEY") ? undefined : context.sentinels?.ANTHROPIC_API_KEY;
  if (key && (!state.primaryApiKey || (context.knownSentinels?.ANTHROPIC_API_KEY || []).includes(state.primaryApiKey))) state.primaryApiKey = key;
  // A bound OAuth token with no credential document has nowhere to be read
  // from: the variable is file-delivered, so never exported. Give it the file
  // a document would, carrying the scopes and plan its credential was
  // recorded with (ADR 26-12-03-730). Claude Code takes a file-read token for
  // inference only with scopes beside it; a setup token's are exactly
  // user:inference, the default when none were recorded. The file is written
  // when absent, when it holds a known old alias of the binding, or when it is
  // still the file init last wrote. A delivered document or a newer local
  // login is kept.
  const oauth = withheld(context, "CLAUDE_CODE_OAUTH_TOKEN") ? undefined : context.sentinels?.CLAUDE_CODE_OAUTH_TOKEN;
  const credentials = ".claude/.credentials.json",
    written = ".config/discobox/claude-code-credentials.sha256";
  let rendered;
  if (oauth) {
    let current, mine;
    try { current = read(credentials); }
    catch (e) { if (e.code !== "ENOENT") throw e; }
    try { mine = read(written).trim(); }
    catch (e) { if (e.code !== "ENOENT") throw e; }
    let replace = current === undefined || hash(current) === mine;
    if (!replace) {
      const login = JSON.parse(current);
      if (!login || typeof login !== "object" || Array.isArray(login)) throw Error("invalid local credentials");
      replace = (context.knownSentinels?.CLAUDE_CODE_OAUTH_TOKEN || []).includes(login.claudeAiOauth?.accessToken);
    }
    if (replace) {
      const recorded = context.metadata?.CLAUDE_CODE_OAUTH_TOKEN || {};
      const content = json(resolveReferences(JSON.parse(normalizer.credentialsFile({
        scopes: Array.isArray(recorded.scopes) && recorded.scopes.length ? recorded.scopes : ["user:inference"],
        subscriptionType: typeof recorded.subscriptionType === "string" && recorded.subscriptionType ? recorded.subscriptionType : undefined,
      }).content), { CLAUDE_CODE_OAUTH_TOKEN: oauth }));
      if (content !== current) rendered = content;
    }
  }
  state.hasCompletedOnboarding = true;
  state.hasSeenAutoDefaultNudge = true;
  state.projects ||= {};
  state.projects[process.cwd()] = { ...state.projects[process.cwd()], hasTrustDialogAccepted: true };
  atomic(".claude.json", json(state));
  if (rendered !== undefined) {
    atomic(credentials, rendered);
    atomic(written, hash(rendered) + "\n");
  }
}
function main() {
  const [id, metadata, mode] = process.argv.slice(2);
  const harness = JSON.parse(fs.readFileSync(metadata, "utf8")).harness || {};
  if (mode === "init") {
    initialize(id, require(path.join(path.dirname(metadata), id + "-normalize.cjs")));
    return;
  }
  if (mode === "guard") {
    process.exitCode = guard(id, harness) ? 0 : 1;
    return;
  }
  throw Error("mode");
}
if (require.main === module)
  try {
    main();
  } catch (error) {
    // Never print exception messages or stacks: parsers and child processes
    // can embed credential contents.
    const reason =
      error instanceof SyntaxError
        ? "invalid-json"
        : ["ENOENT", "EACCES", "EPERM"].includes(error?.code)
          ? "file-unavailable"
          : "operation-failed";
    process.stderr.write(`discobox-capture: ${reason}\n`);
    process.exitCode = 1;
  }
module.exports = { guard, initialize, resolveReferences };
