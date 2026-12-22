// Claude Code's half of a client sign-in (harness/capture/signin.cjs): an
// OAuth sign-in is ~/.claude/.credentials.json's claudeAiOauth, an API key
// .claude.json's primaryApiKey. Claude Code uses a primaryApiKey before an
// OAuth login, so a sign-in of either kind takes out the other's entry. The
// scopes the sign-in was granted go beside its token: Claude Code takes a
// file-read token for inference only with them (ADR 26-12-03-730).
"use strict";

const CREDENTIALS = ".claude/.credentials.json";
const STATE = ".claude.json";

exports.edits = function (signIn, { REFRESH, FAR_FUTURE }) {
  if (signIn.type === "token")
    return [
      { path: STATE, set: [[["primaryApiKey"], signIn.sentinel]] },
      { path: CREDENTIALS, remove: [["claudeAiOauth"]] },
    ];
  const oauth = {
    accessToken: signIn.sentinel,
    refreshToken: REFRESH,
    expiresAt: FAR_FUTURE,
    scopes: signIn.scopes.length ? signIn.scopes : ["user:inference"],
  };
  if (signIn.subscriptionType) oauth.subscriptionType = signIn.subscriptionType;
  return [
    { path: CREDENTIALS, set: [[["claudeAiOauth"], oauth]] },
    { path: STATE, remove: [["primaryApiKey"]] },
  ];
};
