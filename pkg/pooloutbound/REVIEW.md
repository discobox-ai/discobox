# Outbound review

- Check explicit direct, inherited and configured routing separately.
  Keep resolved URLs and credentials out of public responses and diagnostics.
- Test [CA parsing](anchors_test.go) with comments, a malformed block before
  a good one and an unmatched end line. A successful PEM decode can skip
  earlier malformed input and silently install fewer roots than requested.
