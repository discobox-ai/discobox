// The launcher's half of a client sign-in (ADR 26-12-15-359 §3): before every
// launch, write each sign-in that applies to the box into the CLI's own
// credential store, in place of whatever the CLI holds for that provider, and
// once a sign-in is gone, take out what this wrote for it.
//
//   node signin.cjs <harness> <image.json> <writer.cjs> [restore]
//
// Without `restore` the caller holds the credential lock and this writes.
// With it, which is the bundle's credential restore command that the sandbox
// agent runs every pass and the launcher before the CLI starts (ADR
// 26-12-23-117 §2), this first reads without the lock and, only when
// something differs, runs itself again under it.
//
// What applies comes from the context the sandbox agent publishes,
// ~/.config/discobox/harness-sentinels.json: a variable whose metadata names a
// sign-in, with its sentinel. Only a sign-in for a provider of the bundle's
// own `harness.providers`, at that provider's variable, is written. Turning
// it into the CLI's format is the writer's, one per harness: no login is made
// here, and nothing reaches a network.
//
// A writer exports
//
//   edits(signIn, lib) -> [{path, set: [[key, value]], remove: [key],
//                           derived: [key]}]
//
// what to write into JSON files under HOME, a key being an array of field
// names. A derived key is one the CLI derives from the sign-in and stores
// itself, which is never a difference.
//
// lib holds what every writer writes the same: REFRESH, the refresh token a
// CLI is given (the control plane renews), and FAR_FUTURE, the expiry.
//
// A record of what was written, ~/.config/discobox/<harness>-signin.json, is
// how a sign-out finds the entry to take out: one still holding the sentinel
// it was written with, and never one the CLI or the person has replaced since.
// It is written before a file is changed and again after, so a launch that
// stops halfway still knows every entry it may have written.
//
// The lock is ~/.config/discobox/harness-capture.lock. A failure is
// printed, with no detail of a file's contents, and the launch goes on.
"use strict";
const fs = require("fs"),
  path = require("path"),
  crypto = require("crypto"),
  cp = require("child_process");

const REFRESH = "discobox-refresh-happens-in-the-control-plane";
// What a sign-in's file says of its expiry: the control plane renews the
// token behind the sentinel, so the CLI never has to.
const FAR_FUTURE = 4102444800000;
const CONTEXT = ".config/discobox/harness-sentinels.json";
const LOCK = ".config/discobox/harness-capture.lock";
const lib = { REFRESH, FAR_FUTURE };

const json = (value) => JSON.stringify(value, null, 2) + "\n";
const object = (value) =>
  value !== null && typeof value === "object" && !Array.isArray(value);

// safePath is p under HOME, through no symbolic link: a file the box's user
// controls must not send a write elsewhere.
function safePath(p) {
  const home = path.resolve(process.env.HOME),
    absolute = path.resolve(home, p);
  if (!absolute.startsWith(home + path.sep)) throw Error("path");
  let cursor = home;
  for (const part of p.split("/")) {
    cursor = path.join(cursor, part);
    try {
      if (fs.lstatSync(cursor).isSymbolicLink()) throw Error("symlink");
    } catch (e) {
      if (e.code !== "ENOENT") throw e;
    }
  }
  return absolute;
}

// readJSON is the JSON object at p, undefined when there is no file.
function readJSON(p) {
  let raw;
  try {
    const file = safePath(p);
    if (fs.statSync(file).size > 2 * 1024 * 1024) throw Error("size");
    raw = fs.readFileSync(file, "utf8");
  } catch (e) {
    if (e.code === "ENOENT") return undefined;
    throw e;
  }
  const value = JSON.parse(raw);
  if (!object(value)) throw Error("not an object");
  return value;
}

// atomic replaces p whole, so a reader sees the old file or the new one. A
// new file is 0600; keepMode keeps an existing file's mode, and durable syncs
// the file and its directory. runtime.cjs writes through it too.
function atomic(p, content, { durable = false, keepMode = false } = {}) {
  const file = safePath(p);
  fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
  let mode = 0o600;
  if (keepMode) {
    try {
      mode = fs.statSync(file).mode & 0o777;
    } catch (e) {
      if (e.code !== "ENOENT") throw e;
    }
  }
  const temp = file + ".discobox-" + crypto.randomBytes(8).toString("hex");
  const sync = (target) => {
    const fd = fs.openSync(target, "r");
    try {
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }
  };
  try {
    fs.writeFileSync(temp, content, { mode, flag: "wx" });
    if (durable) sync(temp);
    fs.renameSync(temp, file);
    if (durable) sync(path.dirname(file));
  } finally {
    try {
      fs.unlinkSync(temp);
    } catch {}
  }
}
const writeAtomic = (p, content) => atomic(p, content, { keepMode: true });

// withheld reports whether context's sign-ins hold back env from what the
// box writes or saves itself: a sign-in's variable, one the server said it
// displaces, or a numbered form (NAME_2) of either. It is
// sandboxconfig.Withheld's rule, which is the server's.
function withheld(context, env) {
  const numbered = (name, base) =>
    name.startsWith(base + "_") && /^[0-9]+$/.test(name.slice(base.length + 1));
  return Object.entries((context && context.metadata) || {}).some(
    ([name, metadata]) =>
      metadata &&
      object(metadata.signIn) &&
      [name, ...(Array.isArray(metadata.signIn.displaces) ? metadata.signIn.displaces : [])].some(
        (base) => env === base || numbered(env, base),
      ),
  );
}

const at = (doc, key) =>
  key.reduce((value, name) => (object(value) ? value[name] : undefined), doc);

function setAt(doc, key, value) {
  let cursor = doc;
  for (const name of key.slice(0, -1)) {
    if (!object(cursor[name])) cursor[name] = {};
    cursor = cursor[name];
  }
  cursor[key[key.length - 1]] = value;
}

function removeAt(doc, key) {
  const parent = at(doc, key.slice(0, -1));
  if (object(parent) && key[key.length - 1] in parent) {
    delete parent[key[key.length - 1]];
    return true;
  }
  return false;
}

// covers reports whether have holds everything want does, at key. What have
// holds besides is the CLI's, and a null that is gone says the same thing.
function covers(have, want, key, derived) {
  if (derived.some((d) => JSON.stringify(d) === JSON.stringify(key))) return true;
  if (object(want))
    return (
      object(have) &&
      Object.entries(want).every(([name, value]) =>
        covers(have[name], value, [...key, name], derived),
      )
    );
  if (want === null) return have === null || have === undefined;
  return JSON.stringify(have) === JSON.stringify(want);
}

// holds reports whether value still carries sentinel anywhere in it.
const holds = (value, sentinel) =>
  !!sentinel && value !== undefined && JSON.stringify(value).includes(sentinel);

// signIns are the sign-ins context names for the bundle's providers.
function signIns(context, providers) {
  const out = [];
  for (const [env, metadata] of Object.entries(context.metadata || {})) {
    const signIn = metadata && metadata.signIn;
    if (!object(signIn)) continue;
    const provider = providers.find(
      (p) => p.id === signIn.provider && p.envName === env,
    );
    const sentinel = (context.sentinels || {})[env];
    if (!provider || typeof sentinel !== "string" || !sentinel) continue;
    out.push({
      env,
      provider: provider.id,
      type: signIn.type === "oauth" ? "oauth" : "token",
      claims: object(signIn.claims) ? signIn.claims : {},
      scopes: Array.isArray(metadata.scopes) ? metadata.scopes : [],
      subscriptionType:
        typeof metadata.subscriptionType === "string"
          ? metadata.subscriptionType
          : undefined,
      sentinel,
    });
  }
  return out.sort((a, b) => a.env.localeCompare(b.env));
}

// applyEdits writes the writer's edits for every sign-in, and takes out each
// recorded entry no sign-in writes now that still holds its sentinel. When
// that leaves a file holding nothing, it removes the file, since a CLI can
// read an empty file as a login: Codex reads {} as ChatGPT with no plan and
// will not start. It
// returns what is written now, the paths it could not change, and whether any
// file differs. A dry run writes nothing.
function applyEdits(writer, current, recorded, record, dry) {
  const wanted = [];
  const removals = [],
    derived = [];
  for (const signIn of current)
    for (const edit of writer.edits(signIn, lib)) {
      for (const [key, value] of edit.set || [])
        wanted.push({ path: edit.path, key, value, sentinel: signIn.sentinel });
      for (const key of edit.remove || [])
        removals.push({ path: edit.path, key });
      for (const key of edit.derived || []) derived.push({ path: edit.path, key });
    }
  const same = (a, b) =>
    a.path === b.path && JSON.stringify(a.key) === JSON.stringify(b.key);
  const stale = (recorded.written || []).filter(
    (w) => !wanted.some((x) => same(x, w)),
  );
  // Recorded first: whatever happens below, the record names every entry
  // this may leave written.
  if (!dry) record({ written: [...wanted, ...stale] });
  let differs = false;
  const failed = [];
  const kept = [];
  const paths = [
    ...new Set([...wanted, ...removals, ...stale].map((e) => e.path)),
  ];
  for (const p of paths) {
    try {
      const doc = readJSON(p);
      const sets = wanted.filter((w) => w.path === p);
      if (doc === undefined && !sets.length) continue;
      const next = doc || {};
      let changed = false;
      // A sign-in's entries in one file go together, while any of them still
      // holds its sentinel: each then goes that still holds it or is as it
      // was written (Codex's OPENAI_API_KEY: null beside its tokens).
      const mine = stale.filter((w) => w.path === p);
      for (const sentinel of new Set(mine.map((w) => w.sentinel))) {
        const group = mine.filter((w) => w.sentinel === sentinel);
        if (!group.some((w) => holds(at(next, w.key), sentinel))) continue;
        for (const w of group) {
          const value = at(next, w.key);
          if (holds(value, sentinel) || JSON.stringify(value) === JSON.stringify(w.value))
            changed = removeAt(next, w.key) || changed;
        }
      }
      for (const r of removals.filter((r) => r.path === p))
        changed = removeAt(next, r.key) || changed;
      const skip = derived.filter((d) => d.path === p).map((d) => d.key);
      for (const w of sets)
        if (!covers(at(next, w.key), w.value, w.key, skip)) {
          setAt(next, w.key, w.value);
          changed = true;
        }
      differs = differs || changed;
      if (dry) continue;
      if (changed && !Object.keys(next).length)
        fs.rmSync(safePath(p), { force: true });
      else if (changed) writeAtomic(p, json(next));
    } catch {
      failed.push(p);
      kept.push(...stale.filter((w) => w.path === p));
    }
  }
  return { written: [...wanted, ...kept], failed, differs };
}

// run applies the writer's sign-ins and returns the paths it could not
// change. A dry run writes nothing, and returns whether a run would have
// anything to write or report.
function run(harness, image, writer, dry = false) {
  const recordPath = `.config/discobox/${harness}-signin.json`;
  let context = {};
  try {
    context = readJSON(CONTEXT) || {};
  } catch {
    context = {};
  }
  const providers = Array.isArray(image.harness?.providers)
    ? image.harness.providers
    : [];
  const current = signIns(context, providers);
  let recorded = {};
  try {
    recorded = readJSON(recordPath) || {};
  } catch {
    recorded = {};
  }
  if (!current.length && !Object.keys(recorded).length)
    return dry ? false : [];
  // Written only when it says something else, since a restore runs every pass.
  const record = (value) => {
    if (JSON.stringify(value) !== JSON.stringify(recorded))
      writeAtomic(recordPath, json(value));
    recorded = value;
  };
  const result = applyEdits(writer, current, recorded, record, dry);
  if (!dry) {
    if (result.written.length) record({ written: result.written });
    else fs.rmSync(safePath(recordPath), { force: true });
  }
  return dry ? result.differs || result.failed.length > 0 : result.failed;
}

function main() {
  const [harness, imagePath, writerPath, mode] = process.argv.slice(2);
  const image = JSON.parse(fs.readFileSync(imagePath, "utf8"));
  const writer = require(path.resolve(writerPath));
  if (mode === "restore") {
    if (run(harness, image, writer, true))
      underLock([process.execPath, __filename, harness, imagePath, writerPath]);
    return;
  }
  const failed = run(harness, image, writer);
  for (const p of failed)
    process.stderr.write(
      `discobox: could not write the harness config's sign-in into ~/${p}\n`,
    );
  if (failed.length) process.exitCode = 1;
}

// underLock runs argv holding the credential lock, and takes its exit status.
function underLock(argv) {
  const lock = safePath(LOCK);
  fs.mkdirSync(path.dirname(lock), { recursive: true, mode: 0o700 });
  const result = cp.spawnSync("flock", ["-x", lock, ...argv], { stdio: "inherit" });
  if (result.status !== 0) process.exitCode = result.status || 1;
}

if (require.main === module)
  try {
    main();
  } catch {
    // Never print the error: a parser's message can quote a credential.
    process.stderr.write(
      "discobox: could not write the harness config's sign-in\n",
    );
    process.exitCode = 1;
  }

module.exports = { run, signIns, covers, underLock, withheld, safePath, atomic, REFRESH, FAR_FUTURE };
