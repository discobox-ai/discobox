# Harness credential review

- Check additions to `Declaration` against the [pool API](../../pool-agent/api/openapi/pool.yaml)
  and older agents with closed schemas. Keep server-only provider metadata
  outside the delivered declaration.
- Exercise [restore](restore_test.go) with reordered and shortened lists,
  competing fields and a login owned by a launcher. Never log a document.
- Compare legacy recognition against [shipped templates](testdata/shipped-templates.json)
  and suffixes produced by old configuration scripts or migrations.
  Lenient migration can silently leave an unrecognized template literal.
