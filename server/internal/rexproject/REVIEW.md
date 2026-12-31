# Rex review

- Check the client is still live after installing a resumed connection.
  Send terminal close frames before canceling contexts that own the transport.
- Test with `DISCOBOX_TEST_REX` set. Confirm the fake sandbox receives
  `/rex` routes and the project client sees only its own sessions.
- A new data connection sends a snapshot. Wait for the first resize before
  typing a command whose raw output the test expects. For resume, count
  every byte sent, including any shell prompt, or end with `exec cat` to
  silence the prompt.
