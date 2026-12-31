# Sandbox configuration review

- Update [SandboxRuntimeConfig](../../api/openapi/sandbox-agent-only.yaml)
  with the Go wire type. Exercise `TestRuntimeConfigWireRoundTrip` in the
  [agent](../../sandbox-agent/server/runtime_config_test.go) and check
  omission, replay and older agent capabilities.
- Check [merge tests](effective_test.go) with conflicting file paths and
  old save-back records. Keep the legacy rendering fixture independent
  of the current renderer. Test sources-only settings in
  [TestProjectLayer](../../sandbox-agent/sourceconverge/converge_test.go).
- Add variables required for normal startup to [RuntimeEnvVar](runtimeenv.go)
  so a binding cannot replace them with a sentinel.
- Check [Withheld](secretmetadata_test.go), [the launcher](../../harness/capture/signin.cjs)
  and `harnesscred.SignInCovers` together. Exercise displaced variables,
  including numbered forms with `_1` and leading zeros.
