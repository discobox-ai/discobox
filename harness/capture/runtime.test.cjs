"use strict";
const { test } = require("node:test"),
  assert = require("node:assert/strict"),
  fs = require("fs"),
  os = require("os"),
  path = require("path");
const { guard, initialize } = require("./runtime.cjs");
function fixture(id) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "runtime-test-"));
  process.env.HOME = home;
  const harness = require("../" + id + "/image.json").harness;
  const normalizer = id === "claude-code" ? require("../claude-code/claude-code-normalize.cjs") : undefined;
  return {
    home,
    harness,
    normalizer,
    write(p, v) {
      fs.mkdirSync(path.dirname(path.join(home, p)), { recursive: true });
      fs.writeFileSync(
        path.join(home, p),
        typeof v === "string" ? v : JSON.stringify(v),
      );
    },
    close() {
      fs.rmSync(home, { recursive: true, force: true });
    },
  };
}
// nativeStub puts a CLI on PATH whose `auth export` prints store.json, as
// omp's and opencode's do their database's credentials.
function nativeStub(f, id, doc) {
  const bin = path.join(f.home, "bin");
  fs.mkdirSync(bin);
  const old = process.env.PATH;
  process.env.PATH = bin + path.delimiter + old;
  f.write("store.json", doc);
  f.write(
    id === "omp" ? ".omp/agent/agent.db" : ".local/share/opencode/opencode.db",
    "database-marker",
  );
  fs.writeFileSync(
    path.join(bin, id),
    `#!/usr/bin/env node
const fs=require('fs'),p=require('path');const args=process.argv.slice(2).filter(x=>x!=='--standalone');
if(args[1]!=='export')process.exit(3);
process.stdout.write(fs.readFileSync(p.join(process.env.HOME,'store.json')));
`,
    { mode: 0o755 },
  );
  return () => {
    process.env.PATH = old;
  };
}
const posix = {
  skip: process.platform === "win32" && "The native store stub is a POSIX executable",
};

test("launch guard lets the delivered document replace only what Discobox delivered", posix, () => {
  for (const id of ["omp", "opencode"]) {
    const f = fixture(id),
      provider = id === "omp" ? "anthropic" : "openai",
      name = f.harness.providers.find((p) => p.id === provider).envName;
    const store = (key) =>
      id === "omp"
        ? { version: 1, credentials: [{ provider, credential: { type: "api_key", key } }] }
        : [{ id: "cred_discobox_" + provider, integrationID: provider, active: true, value: { type: "api", key } }];
    const restore = nativeStub(f, id, store("local-key"));
    try {
      // Nothing delivered: nothing to import.
      assert.equal(guard(id, f.harness), false);
      f.write(id === "omp" ? ".config/discobox/omp-credentials.json" : ".config/discobox/opencode-credentials.json", store("delivered-sentinel"));
      f.write(".config/discobox/harness-sentinels.json", { sentinels: { [name]: "delivered-sentinel" } });
      // A login made in the box is kept.
      assert.equal(guard(id, f.harness), false);
      // The store holding the delivered login, or an earlier sentinel, is
      // Discobox's own.
      f.write("store.json", store("delivered-sentinel"));
      assert.equal(guard(id, f.harness), true);
      f.write(".config/discobox/harness-sentinels.json", { sentinels: { [name]: "next-sentinel" }, knownSentinels: { [name]: ["delivered-sentinel"] } });
      assert.equal(guard(id, f.harness), true);
      // A sentinel of another provider's variable is not this login's.
      f.write(".config/discobox/harness-sentinels.json", { sentinels: { OTHER_CREDENTIAL: "delivered-sentinel" } });
      f.write(id === "omp" ? ".config/discobox/omp-credentials.json" : ".config/discobox/opencode-credentials.json", store("next-sentinel"));
      assert.equal(guard(id, f.harness), false);
      // Without a database there is nothing to lose.
      fs.rmSync(path.join(f.home, id === "omp" ? ".omp" : ".local/share/opencode"), { recursive: true });
      assert.equal(guard(id, f.harness), true);
    } finally {
      restore();
      f.close();
    }
  }
});

test("launch guard keeps a numbered account only for a provider that takes several", posix, () => {
  const f = fixture("omp");
  const spec = f.harness.providers.find((p) => p.multipleAccounts);
  assert(spec, "omp declares a provider with several accounts");
  const doc = (key) => ({ version: 1, credentials: [{ provider: spec.id, credential: { type: "api_key", key } }] });
  const restore = nativeStub(f, "omp", doc("second-sentinel"));
  try {
    f.write(".config/discobox/omp-credentials.json", doc("first-sentinel"));
    f.write(".config/discobox/harness-sentinels.json", { sentinels: { [spec.envName]: "first-sentinel", [spec.envName + "_2"]: "second-sentinel" } });
    assert.equal(guard("omp", f.harness), true);
    f.write(".config/discobox/harness-sentinels.json", { sentinels: { [spec.envName]: "first-sentinel", [spec.envName + "_1"]: "second-sentinel" } });
    assert.equal(guard("omp", f.harness), false);
  } finally {
    restore();
    f.close();
  }
});

// A client sign-in lives outside the delivered document, so with no
// credential bound through the config there is none. The record sync keeps,
// after a failed sync too, still says which store entries are the image's
// own: a launch after a sign-in or a sign-out runs sync, and a newer login
// still stops it.
test("launch guard reads the record sync keeps, so a sign-in alone is still synced", posix, () => {
  const f = fixture("opencode");
  const row = (key) => ({
    id: "cred_discobox_openai",
    integrationID: "openai",
    active: true,
    value: { type: "key", key },
  });
  const restore = nativeStub(f, "opencode", [row("signin-sentinel")]);
  try {
    assert.equal(guard("opencode", f.harness), false);
    f.write(".local/state/discobox/opencode-credentials.held", [
      row("signin-sentinel"),
    ]);
    assert.equal(guard("opencode", f.harness), true);
    f.write("store.json", [row("new-real-login")]);
    assert.equal(guard("opencode", f.harness), false);
    f.write("store.json", [
      row("signin-sentinel"),
      { id: "local-account", integrationID: "anthropic", active: true, value: { type: "key", key: "local-key" } },
    ]);
    assert.equal(guard("opencode", f.harness), false);
  } finally {
    restore();
    f.close();
  }
});

test("launch guard takes an earlier sentinel from the published history, and fails closed on a context it cannot read", posix, () => {
  const f = fixture("opencode"),
    name = "OPENCODE_OPENAI_CREDENTIAL";
  const row = (key) => ({
    id: "cred_discobox_openai",
    integrationID: "openai",
    active: true,
    value: { type: "key", key },
  });
  const restore = nativeStub(f, "opencode", [row("old-db-sentinel")]);
  try {
    f.write(".config/discobox/opencode-credentials.json", [
      row("current-sentinel"),
    ]);
    assert.equal(guard("opencode", f.harness), false);
    f.write(".config/discobox/harness-sentinels.json", {
      sentinels: { [name]: "current-sentinel" },
      knownSentinels: { [name]: ["old-db-sentinel"] },
    });
    assert.equal(guard("opencode", f.harness), true);
    f.write("store.json", [row("new-real-login")]);
    assert.equal(guard("opencode", f.harness), false);
    f.write("store.json", [row("old-db-sentinel")]);
    for (const broken of [
      '{"sentinels":',
      { sentinels: { [name]: "current-sentinel", OTHER: "old-db-sentinel" }, knownSentinels: { [name]: ["old-db-sentinel"] } },
    ]) {
      f.write(".config/discobox/harness-sentinels.json", broken);
      assert.equal(guard("opencode", f.harness), false);
    }
  } finally {
    restore();
    f.close();
  }
});

test("launcher CLI failures report a fixed reason without input contents", () => {
  const cp = require("child_process");
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runtime-test-"));
  try {
    const image = path.join(dir, "omp-image.json");
    fs.writeFileSync(image, '{"private-token":"do-not-log", broken}');
    const result = cp.spawnSync(process.execPath, [path.join(__dirname, "runtime.cjs"), "omp", image, "guard"], { encoding: "utf8" });
    assert.equal(result.status, 1);
    assert.equal(result.stderr, "discobox-capture: invalid-json\n");
    assert.equal(result.stdout, "");
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test("Claude initialization preserves a local login and preferences across restarts", () => {
 const f=fixture("claude-code");
 try {
  f.write(".claude.json",{primaryApiKey:"newer-local-key",customPreference:true,projects:{"/another":{hasTrustDialogAccepted:true}}});
  initialize("claude-code", f.normalizer);initialize("claude-code", f.normalizer);
  const state=JSON.parse(fs.readFileSync(path.join(f.home,".claude.json"),"utf8"));
  assert.equal(state.primaryApiKey,"newer-local-key");assert.equal(state.customPreference,true);
  assert.equal(state.projects[process.cwd()].hasTrustDialogAccepted,true);
  assert.equal(state.projects["/another"].hasTrustDialogAccepted,true);
  assert.equal(state.hasCompletedOnboarding,true);assert.equal(state.hasSeenAutoDefaultNudge,true);
  f.write(".claude.json","{broken");
  assert.throws(()=>initialize("claude-code", f.normalizer));
  assert.equal(fs.readFileSync(path.join(f.home,".claude.json"),"utf8"),"{broken");
 }finally{f.close();}
});

test("Claude initialization writes the API key sentinel over an earlier one only", () => {
  const f = fixture("claude-code");
  try {
    f.write(".config/discobox/harness-sentinels.json", {
      sentinels: {ANTHROPIC_API_KEY: "sk-ant-api03-current"},
      knownSentinels: {ANTHROPIC_API_KEY: ["sk-ant-api03-old", "sk-ant-api03-current"]},
    });
    f.write(".claude.json", {primaryApiKey: "sk-ant-api03-old"});
    initialize("claude-code", f.normalizer);
    assert.equal(JSON.parse(fs.readFileSync(path.join(f.home, ".claude.json"), "utf8")).primaryApiKey, "sk-ant-api03-current");
  } finally { f.close(); }
});

test("Claude initialization logs in from a bound OAuth token with no credential document", () => {
  const f = fixture("claude-code");
  try {
    f.write(".config/discobox/harness-sentinels.json", {sentinels: {CLAUDE_CODE_OAUTH_TOKEN: "sk-ant-oat01-sentinel"}});
    initialize("claude-code", f.normalizer);
    const p = path.join(f.home, ".claude/.credentials.json");
    assert(fs.existsSync(p), "no .claude/.credentials.json: Claude Code answers Not logged in");
    const oauth = JSON.parse(fs.readFileSync(p, "utf8")).claudeAiOauth;
    assert.equal(oauth.accessToken, "sk-ant-oat01-sentinel");
    assert(oauth.expiresAt > Date.now() + 365 * 24 * 3600e3);
  } finally { f.close(); }
});

test("Claude initialization's OAuth file takes its binding's recorded scopes and plan", () => {
  const f = fixture("claude-code");
  try {
    const sentinels = {CLAUDE_CODE_OAUTH_TOKEN: "sk-ant-oat01-sentinel"};
    const p = path.join(f.home, ".claude/.credentials.json");
    f.write(".config/discobox/harness-sentinels.json", {sentinels});
    initialize("claude-code", f.normalizer);
    // Windows keeps no Unix permission bits.
    if (process.platform !== "win32") assert.equal(fs.statSync(p).mode & 0o777, 0o600);
    let oauth = JSON.parse(fs.readFileSync(p, "utf8")).claudeAiOauth;
    // A setup token's scope, which Claude Code needs beside a file-read token.
    assert.deepEqual(oauth.scopes, ["user:inference"]);
    assert(!("subscriptionType" in oauth));
    // The metadata arrives after the first launch: init's own file follows it.
    f.write(".config/discobox/harness-sentinels.json", {sentinels, metadata: {
      CLAUDE_CODE_OAUTH_TOKEN: {scopes: ["user:inference", "user:profile"], subscriptionType: "max"},
    }});
    initialize("claude-code", f.normalizer);
    oauth = JSON.parse(fs.readFileSync(p, "utf8")).claudeAiOauth;
    assert.deepEqual(oauth.scopes, ["user:inference", "user:profile"]);
    assert.equal(oauth.subscriptionType, "max");
    assert.equal(oauth.accessToken, "sk-ant-oat01-sentinel");
  } finally { f.close(); }
});

test("Claude initialization keeps a delivered or local OAuth login and rewrites an old alias", () => {
  const f = fixture("claude-code");
  try {
    const p = path.join(f.home, ".claude/.credentials.json");
    const login = {claudeAiOauth: {accessToken: "sk-ant-oat01-local", refreshToken: "r", expiresAt: 1, scopes: ["user:profile"]}};
    f.write(".config/discobox/harness-sentinels.json", {
      sentinels: {CLAUDE_CODE_OAUTH_TOKEN: "sk-ant-oat01-current"},
      knownSentinels: {CLAUDE_CODE_OAUTH_TOKEN: ["sk-ant-oat01-old"]},
    });
    f.write(".claude/.credentials.json", login);
    initialize("claude-code", f.normalizer);
    assert.deepEqual(JSON.parse(fs.readFileSync(p, "utf8")), login);
    f.write(".claude/.credentials.json", {claudeAiOauth: {...login.claudeAiOauth, accessToken: "sk-ant-oat01-old"}});
    initialize("claude-code", f.normalizer);
    const oauth = JSON.parse(fs.readFileSync(p, "utf8")).claudeAiOauth;
    assert.equal(oauth.accessToken, "sk-ant-oat01-current");
    assert.deepEqual(oauth.scopes, ["user:inference"]);
    // A local login over init's own file is the person's: it is kept.
    f.write(".claude/.credentials.json", login);
    initialize("claude-code", f.normalizer);
    assert.deepEqual(JSON.parse(fs.readFileSync(p, "utf8")), login);
    f.write(".claude/.credentials.json", "{broken");
    assert.throws(() => initialize("claude-code", f.normalizer));
    assert.equal(fs.readFileSync(p, "utf8"), "{broken");
  } finally { f.close(); }
});

test("Claude initialization writes no OAuth file without a bound token", () => {
  const f = fixture("claude-code");
  try {
    f.write(".config/discobox/harness-sentinels.json", {sentinels: {ANTHROPIC_API_KEY: "sk-ant-api03-sentinel"}});
    initialize("claude-code", f.normalizer);
    assert(!fs.existsSync(path.join(f.home, ".claude/.credentials.json")));
  } finally { f.close(); }
});
