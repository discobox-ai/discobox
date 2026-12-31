# Harness config review

- Check [variants](extends_test.go) and direct registration for equivalent
  name, snapshot and credential validation. Propagate declaration changes
  through parent refresh, variants and copies.
- Check user-controlled endpoints and images again at delivery. Preserve
  provenance through changes and copies.
- Exercise [sign-in](signin_test.go) at multiple and renamed variables.
  Check every covered variable. Replacing one binding must not silently
  break another. Keep tokens out of plain metadata and claims.
- Check [state judgments](signin_states_test.go) with project bindings,
  unrelated credentials and a missing provider.
- Cover [saved-data migration](move_test.go) with a concurrent edit.
  Preserve nil versus empty overrides and leave files alone on sign-out.
