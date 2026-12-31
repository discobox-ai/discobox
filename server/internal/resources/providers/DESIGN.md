# Provider instances

The catalog describes provider types. A project instance supplies the
configuration and credentials used to construct one. Pools own runtime
lifecycle and capacity. [The service](service.go) manages instances while
`sandbox.ProviderManager` builds and caches drivers.

Provider definitions identify secret fields, including nested paths. Split
them into the sealed configuration and return only field names alongside
the public configuration. Validate the reassembled configuration as a whole.
An omitted credential on an ordinary update keeps its previous value and
null clears it. A change to a privileged field requires supplying the secret
fields again because it can redirect credentials.

Disabling a provider stops new placement without discarding the backend
needed for existing pools. Operator-selected defaults can be copied into
new projects. Review the authority shared by every copy before marking a
provider as a default.

## Providers in the configuration file

[Configured providers](configured.go) are whole entries. Prepare validates
the server's definitions and endpoints before the apply transaction.
Invalid configuration prevents startup. Conflicts with stored state produce
diagnostics during startup.

Apply under the project lock. A configuration entry can take over a matching
API instance when unambiguous. When an entry disappears, release an instance
with pools back to API management. Reapply the `default` project's entries
inside the transaction moving the default flag. The API cannot edit an
instance while the file owns it.
