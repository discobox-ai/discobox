# Discobox monitor review

- Mirror [server.yaml](../../../api/openapi/server.yaml) in local decoding
  types. Build fake responses from wire JSON so the same type error cannot
  hide on both sides. Render grants through `secretroute.Format` to retain
  route restrictions.
- In [stream tests](discoboxbox_test.go), interrupt initial and reset replays
  before the ID-only marker. Verify resume, deletion, adoption and late tag
  selection. Elapsed time never establishes completeness.
- Keep `maxHold` inside the [gate's](../../../pool-agent/proxyagent/gate.go)
  inactivity window even when the requested polling interval is longer.
