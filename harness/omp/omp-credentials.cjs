// omp's credential restore (ADR 26-12-23-117 §2): makes each provider omp is
// delivered a login for hold that login and no other, in omp's SQLite store.
//
//   node omp-credentials.cjs restore   the sandbox agent's pass
//   node omp-credentials.cjs launch    the launcher, before omp starts
//
// What is delivered is the credential document the agent installs
// (~/.config/discobox/omp-credentials.json) and the client sign-ins in the
// context it publishes, a sign-in in place of the document's entry for its
// provider. `omp auth export` says what the store holds. `omp auth import`
// adds an OAuth login as a second account, so what differs is written through
// omp's own credential store (omp-signin-store.ts). An account of a provider
// no longer delivered goes if it holds a sentinel the box was delivered.
//
// It reads without the credential lock and takes it only when something
// differs. A store not created yet holds no login, so only a launch writes
// it. What an export holds can be a real token: it stays in this process's
// memory and pipes, and nothing here prints it.
"use strict";
const cp = require("child_process"),
  fs = require("fs"),
  path = require("path");
// signin.cjs is installed beside the harness's other capture scripts.
const { signIns, covers, underLock, safePath, REFRESH, FAR_FUTURE } =
  require("./harness-capture/signin.cjs");

const CONTEXT = ".config/discobox/harness-sentinels.json";
const DOCUMENT = ".config/discobox/omp-credentials.json";
const DATABASE = ".omp/agent/agent.db";

function readJSON(p, missing) {
  let raw;
  try {
    raw = fs.readFileSync(safePath(p), "utf8");
  } catch (e) {
    if (e.code === "ENOENT") return missing;
    throw e;
  }
  return JSON.parse(raw);
}

// credential is a sign-in in omp's export format: a key {type: api_key}; an
// OAuth sign-in {type: oauth} with an expiry omp never reaches. GitHub
// Copilot's token goes in both access and refresh, where omp keeps it.
function credential(signIn) {
  if (signIn.type === "token" && signIn.provider !== "github-copilot")
    return { type: "api_key", key: signIn.sentinel };
  const value = {
    type: "oauth",
    access: signIn.sentinel,
    refresh: signIn.provider === "github-copilot" ? signIn.sentinel : REFRESH,
    expires: FAR_FUTURE,
  };
  if (signIn.claims.accountId) value.accountId = signIn.claims.accountId;
  return value;
}

// delivered is what each provider is to hold, and the sentinels the box was
// delivered earlier and no longer has.
function delivered(image) {
  const context = readJSON(CONTEXT, {});
  const current = new Set(Object.values(context.sentinels || {}));
  const stale = Object.values(context.knownSentinels || {})
    .flat()
    .filter((s) => !current.has(s));
  const want = new Map();
  for (const entry of readJSON(DOCUMENT, {}).credentials || []) {
    const value = entry.credential || {};
    // An entry whose sentinel the box no longer has delivers nothing.
    if (![value.key, value.access, value.refresh].some((v) => current.has(v)))
      continue;
    if (!want.has(entry.provider)) want.set(entry.provider, []);
    want.get(entry.provider).push(value);
  }
  for (const signIn of signIns(context, image.harness?.providers || []))
    want.set(signIn.provider, [credential(signIn)]);
  return { want, stale };
}

// changes are what to write into a store holding have: the providers whose
// accounts are not exactly what they are to hold, and those to take stale
// accounts out of.
function changes({ want, stale }, have) {
  const of = (provider) =>
    have.filter((e) => e.provider === provider).map((e) => e.credential || {});
  const apply = {},
    remove = {};
  for (const [provider, wanted] of want) {
    const held = of(provider);
    const same =
      held.length === wanted.length &&
      wanted.every((w) => held.some((h) => covers(h, w, [], [])));
    if (!same) apply[provider] = wanted;
  }
  for (const { provider, credential } of have) {
    if (want.has(provider)) continue;
    const text = JSON.stringify(credential);
    if (stale.some((s) => text.includes(JSON.stringify(s))))
      remove[provider] = stale;
  }
  return Object.keys(apply).length || Object.keys(remove).length
    ? { apply, remove }
    : undefined;
}

// exported is what omp's store holds, read without creating one.
function exported() {
  try {
    fs.statSync(safePath(DATABASE));
  } catch (e) {
    if (e.code === "ENOENT") return undefined;
    throw e;
  }
  const out = cp.execFileSync("omp", ["auth", "export"], {
    encoding: "utf8",
    timeout: 60000,
    maxBuffer: 4 * 1024 * 1024,
    stdio: ["ignore", "pipe", "ignore"],
  });
  return JSON.parse(out).credentials || [];
}

function main() {
  const [mode] = process.argv.slice(2);
  const image = JSON.parse(
    fs.readFileSync(path.join(__dirname, "omp-image.json"), "utf8"),
  );
  const desired = delivered(image);
  if (!desired.want.size && !desired.stale.length) return;
  let have = exported();
  if (have === undefined) {
    // Nothing to compare, and the launch imports into a new store.
    if (mode === "restore") return;
    have = [];
  }
  const write = changes(desired, have);
  if (!write) return;
  if (mode !== "locked") {
    underLock([process.execPath, __filename, "locked"]);
    return;
  }
  cp.execFileSync("bun", [path.join(__dirname, "omp-signin-store.ts")], {
    input: JSON.stringify(write),
    timeout: 60000,
    stdio: ["pipe", "ignore", "ignore"],
  });
}

if (require.main === module)
  try {
    main();
  } catch {
    // Never print the error: it can quote what a CLI or a parser read.
    process.stderr.write(
      "discobox: could not put the harness config's credentials into omp\n",
    );
    process.exitCode = 1;
  }
