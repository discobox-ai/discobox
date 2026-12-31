# Harness review

## Launch and events

- Exercise signed-out launch, relaunch before the first message and resume
  with a real conversation. Check the installed CLI's session filters.
  A successful exit can still mean the prompt was lost. Include a prompt
  beginning with a dash and one too long for an argument.
- Check restart independently of launch. A reported resume command can
  bypass the wrapper. Verify preparation and required flags survive.
- Keep the event declarations in sync with the installed hooks and
  [mapping tests](hookevent_test.go). Inspect payloads before adding
  events, especially extension events containing prompts or transcripts.

## Credentials

- A credential variable needs both registration validation and recognition
  by `HarnessConfig.CredentialVariable`. Check the server's `routeTables`
  for each new persisted location of routes, including per-type routes.
- Keep read-modify-write operations under
  `~/.config/discobox/harness-capture.lock`, including initialization.
  Use the active sentinel context to decide which logins still apply.
- Test account replacement with an unchanged sentinel, removal after local
  edits, and a second restore that makes no writes. Treat a failed or empty
  export as an error. Keep sensitive exports out of arguments, environment,
  temporary files and diagnostics. Unset inherited exported variables
  before reusing their names in shell.
- For JSON sign-ins return edits to the [engine](capture/signin.cjs).
  Preserve symlink checks and remove only fields still owned by Discobox.
  Run [engine tests](capture/signin.test.cjs) and verify sign-out by
  starting the actual CLI, including when the last credential disappears.
