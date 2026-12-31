# Image cache review

- A [resumed download](stage_resume_test.go) shares a temporary file across
  attempts. After verification and close, retry a failed rename without
  trying to write to the closed file or losing the original error.
- Acquire the index through [lockIndex](imagecache.go). Its per-directory
  mutex queues local contenders before the file lock. A busy caller polling
  the file lock directly can repeatedly win it back and starve other callers.
