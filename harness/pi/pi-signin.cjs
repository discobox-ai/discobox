// pi's half of a client sign-in (harness/capture/signin.cjs): the provider's
// entry in ~/.pi/agent/auth.json, replaced whole. pi reads auth.json before
// a provider's environment variable. A key is {type: api_key}; an OAuth
// sign-in {type: oauth} with an expiry pi never reaches, so it never tries a
// refresh. GitHub Copilot's token is its GitHub token, which pi keeps as the
// refresh token and exchanges for a Copilot token through the proxy, as a
// delivered credential document does.
"use strict";

const AUTH = ".pi/agent/auth.json";

exports.edits = function (signIn, { REFRESH, FAR_FUTURE }) {
  let entry;
  if (signIn.provider === "github-copilot")
    entry = {
      type: "oauth",
      refresh: signIn.sentinel,
      access: "discobox-copilot-token-is-exchanged-in-the-sandbox",
      expires: 0,
    };
  else if (signIn.type === "token")
    entry = { type: "api_key", key: signIn.sentinel };
  else
    entry = {
      type: "oauth",
      access: signIn.sentinel,
      refresh: REFRESH,
      expires: FAR_FUTURE,
    };
  if (signIn.claims.accountId) entry.accountId = signIn.claims.accountId;
  const edit = { path: AUTH, set: [[[signIn.provider], entry]] };
  // The Copilot token pi exchanges its GitHub token for, and its expiry.
  if (signIn.provider === "github-copilot")
    edit.derived = [
      [signIn.provider, "access"],
      [signIn.provider, "expires"],
    ];
  return [edit];
};
