# libghostty-vt module

This package embeds the upstream portable libghostty-vt 1.0.2 small
WebAssembly build. Wazero runs it without cgo or a native Ghostty library on
the sandbox. The module and the accompanying license are from the official
[1.0.2 release](https://release.files.ghostty.org/libghostty-vt/1.0.2/).

The SHA-256 for `ghostty-vt-1.0.2-small.wasm` is
`db63f0ed3525b5b562bdc80158bdca2bbdc1e978f8db5baf28d0db56b3fbdc2a`, as listed
in the [upstream manifest](https://release.files.ghostty.org/libghostty-vt/1.0.2/SHA256SUMS).
When updating the module, check both the C ABI used by this package and the
snapshot wire format against the Rex client.
