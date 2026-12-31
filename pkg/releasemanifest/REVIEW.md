# Release inventory review

- For each role, check [inventory tests](manifest_test.go) for both
  `AllReferences` and platform-specific staging. Every staged asset must
  exist for each platform that selects it. A server-only bundle can
  break arm64 startup if added to every pool's preload list.
- Test older image-based manifests independently of current server startup
  requirements. Check [merge tests](merge_test.go) for disagreement between
  builds, duplicate platforms and incomplete client/server pairs.
