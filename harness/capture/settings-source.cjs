"use strict";
// parse reads a harness's settings file in its own format, for a launcher
// that merges what it owns into one (Codex's trust, trust.cjs).
function jsonc(text) {
  let out = "",
    quoted = false,
    escaped = false;
  for (let i = 0; i < text.length; i++) {
    const c = text[i],
      n = text[i + 1];
    if (quoted) {
      out += c;
      if (escaped) escaped = false;
      else if (c === "\\") escaped = true;
      else if (c === '"') quoted = false;
      continue;
    }
    if (c === '"') {
      quoted = true;
      out += c;
    } else if (c === "/" && n === "/") {
      while (i < text.length && text[i] !== "\n") i++;
      out += "\n";
    } else if (c === "/" && n === "*") {
      i += 2;
      while (i < text.length && !(text[i] === "*" && text[i + 1] === "/")) i++;
      if (i >= text.length) throw Error("comment");
      i++;
    } else out += c;
  }
  // Strip trailing commas only outside strings.
  let clean = "";
  quoted = false;
  escaped = false;
  for (let i = 0; i < out.length; i++) {
    const c = out[i];
    if (!quoted && c === "," && /^\s*[}\]]/.test(out.slice(i + 1))) continue;
    clean += c;
    if (escaped) escaped = false;
    else if (quoted && c === "\\") escaped = true;
    else if (c === '"') quoted = !quoted;
  }
  return JSON.parse(clean);
}
function parse(text, format) {
  if (format === "json") return JSON.parse(text);
  if (format === "jsonc") return jsonc(text);
  if (format === "toml") return require("smol-toml").parse(text);
  if (format === "yaml") return require("yaml").parse(text, { maxAliasCount: 100, uniqueKeys: true });
  throw Error("unsupported settings format");
}
module.exports = { parse };
