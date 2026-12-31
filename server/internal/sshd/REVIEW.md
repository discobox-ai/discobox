# SSH ingress review

- Authorize and dial a direct stream before accepting its SSH channel.
  Test client EOF followed by a response from the remote side.
- Signal `SSHKeyRevoked` after a project key deletion commits. Check both
  grant removal and HTTP peer revocation on active sessions.
- In key-file tests use `newTestHarness` and request `Recheck` after the
  file reaches its final state. Wait for `requireHeld` on all connections
  so registration cannot race the check.
