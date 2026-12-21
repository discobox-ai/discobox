# Providers Review Notes

- **Write a provider's stored config only when its value changes.** The
  manager's build key hashes the stored bytes, and a value spelled
  otherwise (another key order, other spacing, `{}` for none) is other
  bytes. A write that replaces equal config rebuilds the provider on every
  server that has it cached, and closing the old provider powers off its
  pools' VMs when they run on the server's host. The configuration file's
  takeover once did this.
- **A refusal the API owes its callers belongs in this service, not in the
  store.** The server writes providers through the store too, such as the
  default provider's install at every start. A store-level refusal reaches
  those writes, and one the server cannot satisfy stops every later start.
  The refusal of a name the configuration file holds was first put in the
  store's create, where the install would have hit it.
- **Log a refused endpoint by its field, never by the policy's error.** The
  endpoint policy's error quotes the whole value, userinfo and query string
  included. The configuration file's conflicts are logged, and the log can
  leave the host (`server/REVIEW.md`).
