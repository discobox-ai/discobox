# OIDC trust

[Issuer management](service.go) validates algorithms and primes the key
cache before installing settings. Issuer identity and its workload or people
purpose persist across updates. [Authentication](../../auth/DESIGN.md) owns
token verification. Keep project mappings in current database reads so
revocation takes effect independently of key refresh.

Workload rules bind an issuer and matching claims to a project. People
receive roles through project membership and cannot use workload rules.
Adding a people issuer requires authentication, iroh operator access and
compatible live [cluster members](../../cluster/DESIGN.md). Recheck member
levels after installation and signal role changes when removing an issuer so
held requests can end.
