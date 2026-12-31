# Secret review

- Exercise direct writes, create, approval, additions, expiry and cascading
  changes. Check effective route containment in both directions when
  narrowing a secret. Test [stranded bindings](strandingedit_test.go).
- Under the handoff locks recheck the lead's live authority, the child and
  remaining lifetime. Include [PostgreSQL races](handoff_postgres_test.go)
  and [binding updates](bindingrace_postgres_test.go). Test rollback of
  events and delivery marks alongside the data.
- Check raw permission against the binding actually delivering a variable,
  even when an addition replaces nothing. Preserve delegation when changing
  only the use part. Cover [rebind](rebind_test.go) and [raw delegation](rawhandoff_test.go).
- Bound expanded policy routes, including repeated arguments. Show approvers
  effective constraints. Keep receipts and historical snapshots out of
  sandbox request reads and credential values out of audit records.
- Do not follow token endpoint redirects. Treat a malformed successful
  response as a potentially spent refresh token. Check [renewal tests](renew_internal_test.go)
  for cancellation, contention and retry behavior. Keep failure logs free of
  credentials and provider response bodies.
