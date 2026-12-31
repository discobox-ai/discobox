# Provisioning review

- Mark only actual tool installation as `install: true`. A prerequisite
  recorded as installation would disable later adoption after a partial
  failure. Include script inputs in the digest and check existing installs.
- Exercise socket activation before readiness, missing plans, changed
  snapshot files and concurrent runners in [configuration tests](configuration_test.go).
  Recovery should restore a listening socket without starting Docker eagerly.
- Keep package recovery under the same lock as apt-marked scripts. Test
  interrupted installs in [recovery tests](packages_recovery_test.go).
- Attribute output to the originating command even after its step ends.
  Redirect long-lived daemon output away from the agent's pipe. Keep
  progress thresholds above check-in traffic to avoid self-triggered updates.
- Read logs in bounded chunks. Apply the run filter before selecting its tail.
  Clean up only successfully opened sources. Extend `TestRedactLine` for new
  URL forms while retaining hash-route and query coverage.
