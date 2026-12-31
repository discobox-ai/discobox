# Harness credential documents

A [harness](../../harness/DESIGN.md#providers) declares credential files and
the schema for their fields. The pool delivers that declaration with the
resolved harness configuration. This package transforms documents in memory.
The sandbox agent owns file operations.

Only an explicit JSON reference such as `{"$secret":"ENV_NAME"}` at a
declared secret leaf resolves to a sentinel. Ordinary settings stay literal.
[Resolution](resolve.go) leaves unregistered files unchanged. Within a
registered document it rejects a reference outside a declared secret leaf
or one missing its sentinel. Installation first filters out logins whose
variables are unavailable or reserved by a sign-in.

An [entry](entries.go) represents a whole login. Matching a wildcard in a
schema path identifies the login subtree. Otherwise the top-level key groups
the fields. Changing credentials field by field could combine two accounts.
[Restore](restore.go) decides whether to keep, replace or remove a document,
repairing list entries together so a shorter list cannot leave an old login
at its former index.
