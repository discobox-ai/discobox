# WebSocket recordings

The pool proxy and CLI audit reader share the [DBW1 disk format](record.go).
The proxy records complete messages after unmasking, decompression and
redaction. The codec treats payloads as opaque. A capture diagnostic is
distinct from a peer's WebSocket opcode.

A reader can reach EOF between records. A partial header or a missing
nonempty payload means truncation. Discard the record when `Read` returns
an error, even if it also returns a populated buffer. The proxy's spool
budget uses `Cut` to find a whole-record boundary without allocating
payloads. The artifact response reports budget truncation separately
because the shortened recording can still parse cleanly.
