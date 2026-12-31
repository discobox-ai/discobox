# Sandbox creation review

- Exercise primary, included and declared sources. A declaration can
  come from a remote commit. Confine local paths before opening them,
  including submodules. Check explicit overrides in [declared tests](declared_test.go).
- Test guest path and user selection with different host and guest platforms.
  Keep host filesystem operations on the original local paths.
- Check dirty, unborn, linked and non-Git workspaces separately. Exclude
  pending snapshots from both measurement and capture. Disable automatic
  Git maintenance where background writes would race moving a repository.
- Exercise lost create and completion responses, partial multi-source
  delivery and concurrent cleanup in [pending tests](pending_test.go).
  A retry must recover the original snapshot even if the directory changed.
- Read a secret file once. It may be a pipe. Keep speculative Git lookups
  silent and route interactive prompts through the frontend.
- Check both create and refresh when changing credential lending. Never
  report success to a credential helper for a fetch made with a binding.
- Test that [waits](stall_test.go) expire on silence and continue under
  progress. A declared source transfer alone cannot establish delivery.
