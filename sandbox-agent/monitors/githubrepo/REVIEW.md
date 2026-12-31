# GitHub monitor review

- Commit an ETag or time bound only after all work it represents succeeds,
  including watched PR queries. An early marker can turn the next retry into
  a 304. Interrupt a baseline, a paged pass and a first `--since` pass in
  [the poll tests](githubrepo_test.go).
- Model search lag independently of poll frequency. A sleeping sandbox may
  wait longer than the overlap without completing any search.
- Check every page of individual checks before reporting a final result.
  An aggregate failure can coexist with running jobs. Treat unknown
  mergeability as pending.
