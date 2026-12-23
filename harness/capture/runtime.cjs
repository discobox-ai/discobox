"use strict";
// The launch-time writers a harness's launcher runs under
// ~/.config/discobox/harness-capture.lock, before its CLI starts:
//
//   node runtime.cjs claude-code <image.json> init
//
// init writes a delivered credential into Claude Code's own files. It reads
// the sentinels the sandbox agent publishes in
// ~/.config/discobox/harness-sentinels.json, and reads no credential out of
// the box (ADR 26-12-18-506 §1).
const fs = require("fs"),
  path = require("path"),
  crypto = require("crypto");
// The sign-in engine owns writing a file under HOME, and which variables a
// sign-in holds back (ADR 26-12-15-359 §3).
const { safePath, atomic, withheld } = require("./signin.cjs");
// hash is a text's digest, taken of its JSON string as it always was, so the
// record init keeps of the file it wrote still matches after an upgrade.
const hash = (text) =>
  crypto.createHash("sha256").update(JSON.stringify(text)).digest("hex");
const json = (x) => JSON.stringify(x, null, 2) + "\n";
const CONTEXT = ".config/discobox/harness-sentinels.json";
function read(p) {
  const f = safePath(p);
  const st = fs.statSync(f);
  if (!st.isFile() || st.size > 2 * 1024 * 1024) throw Error("file");
  return fs.readFileSync(f, "utf8");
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
// Trust and onboarding are sandbox-local state. Merge only owned fields;
// user preferences remain untouched, and so does a newer local login, until
// the agent's restore puts a delivered one back over it.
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
  if (mode !== "init") throw Error("mode");
  initialize(id, require(path.join(path.dirname(metadata), id + "-normalize.cjs")));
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
module.exports = { initialize, resolveReferences };
