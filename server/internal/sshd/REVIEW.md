# sshd review notes

- A test that changes `authorized_keys` and expects a connection to stay open
  uses `newTestHarness`, which keeps the server's 15-second interval, and asks
  for the re-check with `Recheck()` after the file is in its final state. A
  shorter interval lets a re-check read the file while the test is changing it,
  and the test then fails only now and then.
- A test with two or more connections waits for the server to hold them all
  (`requireHeld`) before it calls `Recheck()`. A re-check can miss a
  connection that isn't registered yet, and the test then passes without
  checking it.
