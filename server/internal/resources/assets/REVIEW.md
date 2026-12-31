# Asset review

- Check [sandbox pins](sandbox_pins_test.go) across a moved tag and a
  deleted or changed harness. Test authorization on cached content too.
- Restrict privileged sources to release references. A project-supplied tag
  must not borrow the server's registry login.
- Verify the completing read before returning the last byte. A client with
  Content-Length may never read EOF. Include manifests in corruption tests.
- Tie detached fetches to service shutdown and check
  [lifecycle tests](lifecycle_test.go) with temporary storage.
