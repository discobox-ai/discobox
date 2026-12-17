"use strict";

exports.entry = (doc) => {
  if (Object.keys(doc).length === 0) return null;
  if (doc.auth_method !== "consumer" || !doc.token)
    throw new Error("unsupported OAuth document");
  return {
    provider: "google-consumer",
    localId: "token",
    value: doc.token,
    raw: doc.token,
  };
};

exports.oauth = (token) => {
  const expiry = Date.parse(token.expiry);
  if (!Number.isFinite(expiry) || typeof token.access_token !== "string" ||
      typeof token.refresh_token !== "string" || !token.refresh_token)
    throw new Error("incomplete OAuth credential");
  return {
    token: token.access_token,
    refreshToken: token.refresh_token,
    accessTokenExpiresAt: expiry,
  };
};

exports.placeholder = (reference) => ({
  access_token: reference,
  token_type: "Bearer",
  // An invalid nonempty value causes the CLI to try local renewal after a 401.
  refresh_token: "",
  expiry: "2100-01-01T00:00:00Z",
});

exports.document = (token) => ({ token, auth_method: "consumer" });
