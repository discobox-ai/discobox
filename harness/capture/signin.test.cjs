"use strict";
const { test } = require("node:test"),
  assert = require("node:assert/strict"),
  fs = require("fs"),
  os = require("os"),
  path = require("path");
const { run } = require("./signin.cjs");
const { initialize } = require("./runtime.cjs");

const image = (folder) => require(`../${folder}/image.json`);
const writer = (folder, id) => require(`../${folder}/${id}-signin.cjs`);

function home() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "signin-test-"));
  process.env.HOME = dir;
  return {
    dir,
    write(p, value) {
      fs.mkdirSync(path.dirname(path.join(dir, p)), { recursive: true });
      fs.writeFileSync(path.join(dir, p), typeof value === "string" ? value : JSON.stringify(value));
    },
    read(p) {
      return JSON.parse(fs.readFileSync(path.join(dir, p), "utf8"));
    },
    exists(p) {
      return fs.existsSync(path.join(dir, p));
    },
    // context is what the sandbox agent publishes for the launchers.
    context(sentinels, metadata) {
      this.write(".config/discobox/harness-sentinels.json", { sentinels, knownSentinels: {}, metadata });
    },
  };
}

const signedIn = (provider, type, extra = {}) => ({ signIn: { provider, type, ...extra } });

test("an OAuth sign-in is Claude Code's login, and a sign-out takes out only what it wrote", () => {
  const h = home();
  h.write(".claude.json", { primaryApiKey: "an in-box key", theme: "dark", projects: { "/w": { trust: true } } });
  h.write(".claude/.credentials.json", { claudeAiOauth: { accessToken: "an in-box login" }, mcpOAuth: { x: 1 } });
  h.context(
    { CLAUDE_CODE_OAUTH_TOKEN: "sentinel-oauth", ANTHROPIC_API_KEY: "sentinel-key" },
    { CLAUDE_CODE_OAUTH_TOKEN: { scopes: ["user:inference", "user:profile"], subscriptionType: "max", ...signedIn("anthropic", "oauth", { displaces: ["ANTHROPIC_API_KEY"] }) } },
  );
  assert.deepEqual(run("claude-code", image("claude-code"), writer("claude-code", "claude-code")), []);
  assert.deepEqual(h.read(".claude/.credentials.json"), {
    claudeAiOauth: {
      accessToken: "sentinel-oauth",
      refreshToken: "discobox-refresh-happens-in-the-control-plane",
      expiresAt: 4102444800000,
      scopes: ["user:inference", "user:profile"],
      subscriptionType: "max",
    },
    mcpOAuth: { x: 1 },
  });
  // The key Claude Code would use first is gone; the person's state is not.
  assert.deepEqual(h.read(".claude.json"), { theme: "dark", projects: { "/w": { trust: true } } });

  // init, which runs next, leaves both variables to the sign-in.
  initialize("claude-code", require("../claude-code/claude-code-normalize.cjs"));
  assert.equal(h.read(".claude/.credentials.json").claudeAiOauth.accessToken, "sentinel-oauth");
  assert.equal(h.read(".claude.json").primaryApiKey, undefined);

  // Signed out: the entry still holding the sentinel goes; the rest stays.
  h.context({ ANTHROPIC_API_KEY: "sentinel-key" }, {});
  run("claude-code", image("claude-code"), writer("claude-code", "claude-code"));
  assert.deepEqual(h.read(".claude/.credentials.json"), { mcpOAuth: { x: 1 } });
  assert.equal(h.exists(".config/discobox/claude-code-signin.json"), false);
});

test("a sign-out leaves an entry the CLI has rewritten since", () => {
  const h = home();
  h.context({ CLAUDE_CODE_OAUTH_TOKEN: "sentinel-oauth" }, { CLAUDE_CODE_OAUTH_TOKEN: signedIn("anthropic", "oauth") });
  run("claude-code", image("claude-code"), writer("claude-code", "claude-code"));
  h.write(".claude/.credentials.json", { claudeAiOauth: { accessToken: "the person's own login" } });
  h.context({}, {});
  run("claude-code", image("claude-code"), writer("claude-code", "claude-code"));
  assert.deepEqual(h.read(".claude/.credentials.json"), { claudeAiOauth: { accessToken: "the person's own login" } });
});

test("an API key sign-in is Claude Code's primaryApiKey and takes out its OAuth login", () => {
  const h = home();
  h.write(".claude/.credentials.json", { claudeAiOauth: { accessToken: "in-box" } });
  h.context({ ANTHROPIC_API_KEY: "sentinel-key" }, { ANTHROPIC_API_KEY: signedIn("anthropic-key", "token") });
  run("claude-code", image("claude-code"), writer("claude-code", "claude-code"));
  assert.equal(h.read(".claude.json").primaryApiKey, "sentinel-key");
  // The OAuth login was all the file held, so the file goes with it.
  assert.equal(h.exists(".claude/.credentials.json"), false);
});

test("a ChatGPT sign-in is Codex's tokens, with the recorded account", () => {
  const h = home();
  h.write(".codex/auth.json", { OPENAI_API_KEY: "sk-in-box", auth_mode: "apikey", extra: 1 });
  h.context(
    { CODEX_OAUTH_TOKEN: "sentinel-codex" },
    { CODEX_OAUTH_TOKEN: signedIn("openai", "oauth", { claims: { accountId: "acct-1", subscriptionType: "pro" } }) },
  );
  run("codex", image("codex-cli"), writer("codex-cli", "codex"));
  const auth = h.read(".codex/auth.json");
  assert.equal(auth.OPENAI_API_KEY, null);
  assert.equal(auth.auth_mode, undefined);
  assert.equal(auth.extra, 1);
  assert.equal(auth.tokens.access_token, "sentinel-codex");
  assert.equal(auth.tokens.account_id, "acct-1");
  const claims = JSON.parse(Buffer.from(auth.tokens.id_token.split(".")[1], "base64url"));
  assert.deepEqual(claims["https://api.openai.com/auth"], { chatgpt_account_id: "acct-1", chatgpt_plan_type: "pro" });
  h.context({}, {});
  run("codex", image("codex-cli"), writer("codex-cli", "codex"));
  assert.deepEqual(h.read(".codex/auth.json"), { extra: 1 });
});

test("a key sign-in is Codex's OPENAI_API_KEY alone", () => {
  const h = home();
  h.write(".codex/auth.json", { tokens: { access_token: "in-box" }, last_refresh: "x" });
  h.context({ OPENAI_API_KEY: "sentinel-key" }, { OPENAI_API_KEY: signedIn("openai-key", "token") });
  run("codex", image("codex-cli"), writer("codex-cli", "codex"));
  assert.deepEqual(h.read(".codex/auth.json"), { OPENAI_API_KEY: "sentinel-key" });
});

test("a sign-out removes a file it leaves holding nothing, which Codex would read as a login", () => {
  for (const before of [undefined, { tokens: { access_token: "in-box" }, last_refresh: "x" }]) {
    const h = home();
    if (before) h.write(".codex/auth.json", before);
    h.context({ OPENAI_API_KEY: "sentinel-key" }, { OPENAI_API_KEY: signedIn("openai-key", "token") });
    run("codex", image("codex-cli"), writer("codex-cli", "codex"));
    assert.deepEqual(h.read(".codex/auth.json"), { OPENAI_API_KEY: "sentinel-key" });
    h.context({}, {});
    assert.deepEqual(run("codex", image("codex-cli"), writer("codex-cli", "codex")), []);
    assert.equal(h.exists(".codex/auth.json"), false);
    assert.equal(h.exists(".config/discobox/codex-signin.json"), false);
  }
});

test("pi's entry for the provider is replaced and every other is kept", () => {
  const h = home();
  h.write(".pi/agent/auth.json", { anthropic: { type: "oauth", access: "in-box" }, openai: { type: "api_key", key: "mine" } });
  h.context(
    { PI_ANTHROPIC_CREDENTIAL: "sentinel-a", PI_XAI_CREDENTIAL: "sentinel-x", PI_OPENAI_CREDENTIAL: "sentinel-o" },
    {
      PI_ANTHROPIC_CREDENTIAL: signedIn("anthropic", "oauth"),
      PI_XAI_CREDENTIAL: signedIn("xai", "token"),
      // Not the bundle's variable for the provider: never written.
      PI_OPENAI_CREDENTIAL: signedIn("anthropic", "token"),
      // A provider the bundle does not declare.
      ELSEWHERE: signedIn("elsewhere", "token"),
    },
  );
  run("pi", image("pi"), writer("pi", "pi"));
  assert.deepEqual(h.read(".pi/agent/auth.json"), {
    anthropic: { type: "oauth", access: "sentinel-a", refresh: "discobox-refresh-happens-in-the-control-plane", expires: 4102444800000 },
    openai: { type: "api_key", key: "mine" },
    xai: { type: "api_key", key: "sentinel-x" },
  });
});

test("a file that does not parse is reported and left alone", () => {
  const h = home();
  h.write(".pi/agent/auth.json", "{not json");
  h.context({ PI_XAI_CREDENTIAL: "sentinel-x" }, { PI_XAI_CREDENTIAL: signedIn("xai", "token") });
  assert.deepEqual(run("pi", image("pi"), writer("pi", "pi")), [".pi/agent/auth.json"]);
  assert.equal(fs.readFileSync(path.join(h.dir, ".pi/agent/auth.json"), "utf8"), "{not json");
});

test("an opencode sign-in is an entry of the file sync imports", () => {
  const h = home();
  h.context(
    { OPENCODE_OPENAI_CREDENTIAL: "sentinel-o" },
    { OPENCODE_OPENAI_CREDENTIAL: signedIn("openai", "oauth", { claims: { accountId: "acct-1" } }) },
  );
  run("opencode", image("opencode"), writer("opencode", "opencode"));
  assert.deepEqual(h.read(".config/discobox/opencode-signins.json"), {
    openai: {
      integrationID: "openai",
      value: {
        type: "oauth",
        methodID: "chatgpt-browser",
        access: "sentinel-o",
        refresh: "discobox-refresh-happens-in-the-control-plane",
        expires: 4102444800000,
        metadata: { accountID: "acct-1" },
      },
    },
  });
});

// The stand-in for bun is a shell script, which Windows cannot run. The
// launcher it stands in for runs only in a Linux discobox.
const noShell = process.platform === "win32" && "a shell script stands in for bun";

// ompLibexec is omp's capture scripts laid out as its image installs them,
// with a stand-in `omp` whose export is store.json and a stand-in `bun` that
// records what it is told to write.
function ompLibexec(h) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "omp-libexec-"));
  fs.mkdirSync(path.join(dir, "harness-capture"));
  for (const [from, to] of [
    ["../omp/omp-credentials.cjs", "omp-credentials.cjs"],
    ["../omp/image.json", "omp-image.json"],
    ["signin.cjs", "harness-capture/signin.cjs"],
  ])
    fs.copyFileSync(path.join(__dirname, from), path.join(dir, to));
  const told = path.join(dir, "told.json");
  fs.writeFileSync(path.join(dir, "bun"), `#!/bin/sh\ncat >> "${told}"\necho >> "${told}"\n`, { mode: 0o755 });
  fs.writeFileSync(path.join(dir, "omp"), `#!/bin/sh\n[ "$*" = "auth export" ] && cat "${path.join(h.dir, "store.json")}"\n`, { mode: 0o755 });
  return {
    run(mode) {
      const result = require("child_process").spawnSync(process.execPath, [path.join(dir, "omp-credentials.cjs"), mode], {
        encoding: "utf8",
        env: { ...process.env, HOME: h.dir, PATH: dir + path.delimiter + process.env.PATH },
      });
      assert.equal(result.status, 0, result.stderr);
    },
    // writes are what the store was told to write since the last call.
    writes() {
      if (!fs.existsSync(told)) return [];
      const lines = fs.readFileSync(told, "utf8").trim().split("\n").map((line) => JSON.parse(line));
      fs.rmSync(told);
      return lines;
    },
  };
}

test("omp's restore makes a delivered provider hold its login and no other", { skip: noShell }, () => {
  const h = home();
  const omp = ompLibexec(h);
  const key = (provider, value) => ({ provider, credential: { type: "api_key", key: value } });
  h.context({ OMP_OPENAI_CREDENTIAL: "sentinel-o" }, {});
  h.write(".config/discobox/omp-credentials.json", {
    version: 1,
    credentials: [key("openai", "sentinel-o"), key("anthropic", "sentinel-unbound")],
  });
  // A store omp has not created yet is the launch's to write.
  omp.run("restore");
  assert.deepEqual(omp.writes(), []);
  omp.run("launch");
  assert.deepEqual(omp.writes(), [{ apply: { openai: [{ type: "api_key", key: "sentinel-o" }] }, remove: {} }]);

  h.write(".omp/agent/agent.db", "database-marker");
  h.write("store.json", { credentials: [key("openai", "sentinel-o"), key("groq", "the-boxs-own")] });
  omp.run("restore");
  assert.deepEqual(omp.writes(), []);

  // A login made in the box for a delivered provider, beside or in place of
  // the delivered one.
  h.write("store.json", { credentials: [key("openai", "sentinel-o"), key("openai", "sk-real")] });
  omp.run("restore");
  assert.deepEqual(omp.writes(), [{ apply: { openai: [{ type: "api_key", key: "sentinel-o" }] }, remove: {} }]);
});

test("omp's restore writes a sign-in in place of its provider's entry, and takes it out after", { skip: noShell }, () => {
  const h = home();
  const omp = ompLibexec(h);
  h.context(
    { OMP_OPENAI_CODEX_CREDENTIAL: "sentinel-c" },
    { OMP_OPENAI_CODEX_CREDENTIAL: signedIn("openai-codex", "oauth", { claims: { accountId: "acct-1" } }) },
  );
  h.write(".omp/agent/agent.db", "database-marker");
  h.write("store.json", { credentials: [] });
  omp.run("restore");
  const codex = { type: "oauth", access: "sentinel-c", refresh: "discobox-refresh-happens-in-the-control-plane", expires: 4102444800000, accountId: "acct-1" };
  assert.deepEqual(omp.writes(), [{ apply: { "openai-codex": [codex] }, remove: {} }]);

  // The same sentinel now stands for another account.
  h.write("store.json", { credentials: [{ provider: "openai-codex", credential: { ...codex, accountId: "acct-0" } }] });
  omp.run("restore");
  assert.deepEqual(omp.writes(), [{ apply: { "openai-codex": [codex] }, remove: {} }]);

  h.write("store.json", { credentials: [{ provider: "openai-codex", credential: codex }] });
  h.write(".config/discobox/harness-sentinels.json", {
    sentinels: {},
    knownSentinels: { OMP_OPENAI_CODEX_CREDENTIAL: ["sentinel-c"] },
  });
  omp.run("restore");
  assert.deepEqual(omp.writes(), [{ apply: {}, remove: { "openai-codex": ["sentinel-c"] } }]);
});

test("a restore of a sign-in writes only what differs, and leaves what the CLI derives", { skip: noShell }, () => {
  const h = home();
  h.context(
    { PI_GITHUB_COPILOT_CREDENTIAL: "sentinel-gh" },
    { PI_GITHUB_COPILOT_CREDENTIAL: signedIn("github-copilot", "token") },
  );
  run("pi", image("pi"), writer("pi", "pi"));
  const doc = h.read(".pi/agent/auth.json");
  doc["github-copilot"] = { ...doc["github-copilot"], access: "exchanged", expires: 99, extra: true };
  h.write(".pi/agent/auth.json", doc);
  assert.equal(run("pi", image("pi"), writer("pi", "pi"), true), false);
  doc["github-copilot"].refresh = "a-real-token";
  h.write(".pi/agent/auth.json", doc);
  assert.equal(run("pi", image("pi"), writer("pi", "pi"), true), true);
  assert.equal(h.read(".pi/agent/auth.json")["github-copilot"].refresh, "a-real-token", "a dry run wrote");
  const restore = require("child_process").spawnSync(
    process.execPath,
    [path.join(__dirname, "signin.cjs"), "pi", path.join(__dirname, "../pi/image.json"), path.join(__dirname, "../pi/pi-signin.cjs"), "restore"],
    { encoding: "utf8" },
  );
  assert.equal(restore.status, 0, restore.stderr);
  assert.equal(h.read(".pi/agent/auth.json")["github-copilot"].refresh, "sentinel-gh");
});

test("withheld is the server's rule: a sign-in, what it displaces and their numbered forms", () => {
  const { withheld } = require("./signin.cjs");
  const context = {
    metadata: {
      OAUTH: { signIn: { provider: "p", type: "oauth", displaces: ["KEY"] } },
      OTHER: { scopes: ["a"] },
    },
  };
  for (const [env, want] of Object.entries({
    OAUTH: true, OAUTH_2: true, KEY: true, KEY_12: true, KEY_1: true, KEY_02: true,
    OTHER: false, KEY_X: false, OAUTHX: false, KEY_: false,
  }))
    assert.equal(withheld(context, env), want, env);
  assert.equal(withheld({}, "OAUTH"), false);
});
