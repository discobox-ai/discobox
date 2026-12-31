# Approval review

- Compare both approval UIs with the server for a combined binding, an
  addition and a rebind. Use the shared plan for refusals and sentinel
  reuse as well as the grants that change.
- Check [ordering tests](plan_test.go) when changing tie breaks. Clients
  and storage can have different timestamp precision.
- A route absent from the preview's existing list is new as written.
  That comparison alone does not establish wider access.
