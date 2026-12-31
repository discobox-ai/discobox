# Policy review

- Derive the approval description and granted routes from the same
  `ResolveDocument` result. Treat documents from sandboxes as untrusted.
- Check duplicate keys, ambiguous fields and arguments that could broaden
  paths. Bound cumulative expansion before appending. A small template can
  repeat a large default many times. See [policy tests](policy_test.go).
