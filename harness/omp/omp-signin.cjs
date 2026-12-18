// omp's half of a client sign-in (harness/capture/signin.cjs). omp keeps its
// credentials in SQLite (agent.db). `omp auth import` replaces only the same
// account's login, and omp has no command to drop the others, so this runs
// omp-signin-store.ts under omp's own Bun, which sets each signed-in
// provider's credentials to the sign-in alone through omp's own credential
// store (replaceAuthCredentials). That ends the provider's other accounts,
// a login made in the box included (ADR 26-12-15-359, Consequences). After a
// sign-out it drops the credential still holding the sign-in's sentinel.
//
// A credential is omp's export format: a key {type: api_key}; an OAuth
// sign-in {type: oauth} with an expiry omp never reaches. GitHub Copilot's
// token goes in both access and refresh, where omp keeps it.
"use strict";
const cp = require("child_process"),
  path = require("path");

function credential(signIn, REFRESH, FAR_FUTURE) {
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

exports.store = function (signIns, recorded, { REFRESH, FAR_FUTURE }) {
  const apply = {};
  for (const signIn of signIns) apply[signIn.provider] = credential(signIn, REFRESH, FAR_FUTURE);
  const remove = {};
  for (const [provider, sentinel] of Object.entries(recorded))
    if (!apply[provider]) remove[provider] = sentinel;
  const next = {};
  for (const signIn of signIns) next[signIn.provider] = signIn.sentinel;
  if (!Object.keys(apply).length && !Object.keys(remove).length)
    return { recorded: next };
  try {
    cp.execFileSync(
      "bun",
      [path.join(__dirname, "omp-signin-store.ts")],
      {
        input: JSON.stringify({ apply, remove }),
        timeout: 60000,
        stdio: ["pipe", "ignore", "ignore"],
      },
    );
  } catch {
    // What was recorded stays, so the next launch takes out what this one
    // could not.
    return { recorded: { ...recorded, ...next }, failed: [".omp/agent/agent.db"] };
  }
  return { recorded: next };
};
