"use strict";
const { test } = require("node:test"),
  assert = require("node:assert/strict"),
  fs = require("fs"),
  os = require("os"),
  path = require("path");
const { initialize } = require("./runtime.cjs");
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
test("launcher CLI failures report a fixed reason without input contents", () => {
  const cp = require("child_process");
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runtime-test-"));
  try {
    fs.writeFileSync(path.join(dir, ".claude.json"), '{"private-token":"do-not-log", broken}');
    fs.copyFileSync(path.join(__dirname, "../claude-code/claude-code-normalize.cjs"), path.join(dir, "claude-code-normalize.cjs"));
    fs.copyFileSync(path.join(__dirname, "../claude-code/image.json"), path.join(dir, "claude-code-image.json"));
    const result = cp.spawnSync(process.execPath, [path.join(__dirname, "runtime.cjs"), "claude-code", path.join(dir, "claude-code-image.json"), "init"], { encoding: "utf8", env: { ...process.env, HOME: dir } });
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
