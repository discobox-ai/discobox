// opencode's half of a client sign-in (harness/capture/signin.cjs). opencode
// keeps credentials in SQLite, which only its own commands write, so a
// sign-in is written as an entry of the interchange format
// `opencode-credentials sync` imports, in a file of its own,
// ~/.config/discobox/opencode-signins.json, by provider. sync takes it over
// the delivered document's entry for that provider, as the image's own
// credential, active. An OAuth sign-in's method is the one opencode's own
// login of that provider records (opencode-credentials from_auth_json).
"use strict";

const SIGNINS = ".config/discobox/opencode-signins.json";

const methods = { openai: "chatgpt-browser", "github-copilot": "device", xai: "device", opencode: "device" };

exports.edits = function (signIn, { REFRESH, FAR_FUTURE }) {
  let value;
  if (signIn.type === "token") value = { type: "key", key: signIn.sentinel };
  else {
    value = {
      type: "oauth",
      methodID: methods[signIn.provider] || "oauth",
      access: signIn.sentinel,
      refresh: REFRESH,
      expires: FAR_FUTURE,
    };
    if (signIn.claims.accountId) value.metadata = { accountID: signIn.claims.accountId };
  }
  return [{ path: SIGNINS, set: [[[signIn.provider], { integrationID: signIn.provider, value }]] }];
};
