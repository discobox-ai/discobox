# sshd review notes

- A test that makes a path unwritable with `chmod` skips on Windows as well as
  for root. Why: Windows maps a mode to the read-only attribute, which does not
  stop a delete inside a directory, so the test fails there instead of
  exercising the refusal.
