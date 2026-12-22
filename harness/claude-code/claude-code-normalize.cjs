"use strict";
// credentialsFile is the credentials document init writes for a bound
// CLAUDE_CODE_OAUTH_TOKEN (runtime.cjs), with the scopes and plan its
// credential was recorded with.
exports.credentialsFile = (oauth, envName = "CLAUDE_CODE_OAUTH_TOKEN") => ({
  path: ".claude/.credentials.json",

  content: JSON.stringify(
    {
      claudeAiOauth: {
        // Only this credential leaf is bound to a sentinel.
        accessToken: { $secret: envName },
        refreshToken: "discobox-refresh-happens-in-the-control-plane",
        expiresAt: 4102444800000,
        scopes: oauth.scopes,
        subscriptionType: oauth.subscriptionType,
      },
    },
    null,
    2,
  ),
});
