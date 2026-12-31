# Jobs

The jobs API projects the [reconcile engine's](../../reconcile/DESIGN.md)
dirty set. Completed work disappears. Look at the resource for its outcome.

[markInProject](service.go) checks both the resource type and the project
prefix. It admits pool, sandbox, sentinel, proxy policy and power marks.
Apply this check to listing, lookup and forcing. A decoded job ID alone
does not establish project scope.

A future deadline with no failed attempts is a healthy timer. A future
deadline after failures represents backoff. Forcing an unclaimed job advances
the existing mark without clearing attempts. A job observed as running
returns a conflict.
