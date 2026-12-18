// Codex's half of a client sign-in (harness/capture/signin.cjs), in
// ~/.codex/auth.json. A ChatGPT sign-in is `tokens`, with OPENAI_API_KEY null:
// Codex uses a key when one is there. Codex reads the account and plan from
// the id_token's claims, so it is one carrying the sign-in's recorded claims
// and nothing else, unsigned, as save-back's is (codex-normalize.cjs). An API
// key is OPENAI_API_KEY alone. Either takes out auth_mode, which would
// otherwise choose between them, and last_refresh goes with the tokens.
"use strict";

const AUTH = ".codex/auth.json";

function idToken(claims) {
  const b64url = (value) =>
    Buffer.from(JSON.stringify(value), "utf8").toString("base64url");
  const auth = {};
  if (claims.accountId) auth.chatgpt_account_id = claims.accountId;
  if (claims.subscriptionType) auth.chatgpt_plan_type = claims.subscriptionType;
  return `${b64url({ alg: "none", typ: "JWT" })}.${b64url({ "https://api.openai.com/auth": auth })}.discobox`;
}

exports.edits = function (signIn, { REFRESH, FAR_FUTURE }) {
  if (signIn.type === "token")
    return [
      {
        path: AUTH,
        set: [[["OPENAI_API_KEY"], signIn.sentinel]],
        remove: [["tokens"], ["last_refresh"], ["auth_mode"]],
      },
    ];
  const claims = { ...signIn.claims };
  if (!claims.subscriptionType && signIn.subscriptionType)
    claims.subscriptionType = signIn.subscriptionType;
  const tokens = {
    id_token: idToken(claims),
    access_token: signIn.sentinel,
    refresh_token: REFRESH,
  };
  if (claims.accountId) tokens.account_id = claims.accountId;
  return [
    {
      path: AUTH,
      set: [
        [["tokens"], tokens],
        [["OPENAI_API_KEY"], null],
        [["last_refresh"], "2100-01-01T00:00:00Z"],
      ],
      remove: [["auth_mode"]],
    },
  ];
};
