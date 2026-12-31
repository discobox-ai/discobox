# Monitor review

- Load an explicit script path alone. Directory discovery applies only to
  declaration directories. Adjacent documentation can have the same basename.
- In [runner tests](runner_test.go), race completion with an update and a
  disable followed by a new enable. An old runner must leave the new file
  and baseline intact.
- Validate queue names read from disk before deriving paths. Exercise queue
  moves during a stream, concurrent pops and replacement after a claim in
  [queue tests](queue_test.go) and runner tests.
- Escape control characters in human-readable event and log output.
  Treat script output as third-party text.
