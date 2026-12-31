# Console review

## Focus and layout

- Route keys, paste and mouse to the foremost layer. A control consuming
  a press owns the gesture. Check leader handling against
  [pane bindings](pane_keymap_test.go), including when input is buffered.
- Mark a control from the cell coordinates used to draw it. Recompute
  layout after mouse edits as well as keys. Test 80×24, wide graphemes,
  wrapped input, hidden panels and monochrome overlays.
- Clear a selection if its text changed. Keep the trusted final row visibly
  distinct from what the sandbox can draw, including under the [palette](palette_test.go).
- Avoid unsolicited single-key dialogs over a live terminal. A paste can
  originate in a box. Require a decision before uploading local files it names.

## Concurrent work

- Test replies arriving after dismissal, server switch and workspace
  parking. Every poll needs an owner and a deadline. A stale reply cannot
  clear a newer operation's busy indicator or replace its dialog.
- Keep the selected box through reordering. Test equal IDs on different
  servers and a server missing from a partial result in [server tests](servers_test.go).
- Close files-changed sessions through `closeReview` on every exit.
  Check one-shot attach exits without opening the list.
- In driver tests create fakes and channels inside the test bubble. Wait
  for the model to apply the response before asserting on its state.

## Approval

- Verify the requester using server-owned identity. Escape untrusted
  labels on display and preserve original values for unchanged fields.
- Check add versus replace for the full binding scope. Test use and
  delegation separately, including a denied part with no overrides.
  Repeat the read-to-end check after edits in the [approval tests](approval_controls_test.go).
- Serialize credential prompts with the active operation and preserve its
  terminal handoff. Never treat an untrusted refusal as permission to sign in.
