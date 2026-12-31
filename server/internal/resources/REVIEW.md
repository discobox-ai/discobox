# Resource review

- Check user-supplied names on every creation and update path, including
  variants and copies. Use `services.CheckName` or the resource's stricter
  validator and escape names at terminal rendering.
- Apply static credential and delegation checks to every path that grants
  access. Keep route enforcement consistent with the pool.
- Check the [handler boundary test](../handlers/boundary_test.go) when
  exposing new service functionality.
