package model

// ErrorTypeStartSuperseded is the RFC 9457 `type` the server sets on the 409 of
// a start that a newer power instruction replaced (ADR 26-12-22-301 §3).
//
// A start's other 409s don't carry it, and they call for the opposite response.
// One of them is a start that the server accepted and stopped waiting for: the
// sandbox can then come up because of that same start, and that start can still
// fail.
const ErrorTypeStartSuperseded = "https://discobox.ai/errors/start-superseded"
