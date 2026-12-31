# Credential route review

- Test expiry and two grants that each cover only part of a request in
  [grant tests](grant_test.go). A retired judge or active block invalidates
  the entire affected list. Check [legacy policy](legacy_test.go).
- Exercise nested escapes, dot segments and encoded delimiters in
  [decision tests](decide_test.go). Check ambiguity on each reading.
  Test [Git](git_test.go) with a misleading smart HTTP suffix.
- Include method overrides, multiple GraphQL operations and root fields,
  and batched MCP calls. Verify the corresponding [containment](contain_test.go)
  rules and their cost limits.
- A wildcard host grants no body or message placement on its own.
  Check duplicate keys, exact numeric comparisons and multiple substitutions
  against the original [message](message_test.go).
- Keep allocation tests serial and stop background work. `parseAllocates`
  measures process-wide allocation and needs warm-up before each sample.
