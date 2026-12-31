# Source references

[Parse](sourceref.go) interprets `LOCATION[@REF][//PATH]` without disk
access. A GitHub shorthand can also be a local path. The caller with
filesystem access uses `Resolve` to decide, then passes that decision to
readers such as the console. Use `Expand` where directories are excluded.
The [creation interface](../../cli/internal/sandboxcreate/DESIGN.md)
decides which forms each input accepts.

| Comparison | Use |
| --- | --- |
| `RepositoryKey` | Group versions and subdirectories of one repository. |
| `Key` | Compare sources including ref and path across transport spellings. |
| `CloneKey` | Deduplicate choices that will actually be fetched. Transport changes credential selection and connection protection. |

Display accepts the caller's home directory. A shortened reference must
resolve back to the same clone choice.
