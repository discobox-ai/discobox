# Pool outbound routing

An override selects a complete configuration. The server resolves intent
once. [Resolved settings](config.go) contain private routing and trust
material for bootstrap and runtime use. An empty HTTP or HTTPS endpoint
in the resolved settings selects direct access for that protocol. Only
explicit inheritance reads process proxy settings during resolution.

An inherited endpoint matching the enclosing sandbox's delivered proxy
can be represented as a logical forwarder. Docker maps it through the
bridge. VM drivers supply a transport URL for the [relay](relay.go).
Do not reinterpret arbitrary localhost addresses this way.

Managed OCI processes mark the environment with
`DISCOBOX_PROXY_ENVIRONMENT=managed` so [runcca](../runcca) can distinguish
pool configuration from a nested process inheriting sandbox settings.
