# Pool outbound review notes

- Never read `pem.Decode` returning nil as "only non-PEM text is left": it
  skips a malformed block (truncated, mismatched END, bad base64) and decodes
  the next good one. Decode each block from its own `-----BEGIN` line, refuse
  one that does not decode there, and refuse an `-----END` line in the text
  skipped as outside any block (a block that lost its BEGIN line), or a
  truncated CA paste is silently trusted as one CA fewer.
