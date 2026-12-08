package desknotify

import "context"

// notify has no Windows backend yet: a toast from an unpackaged program needs
// an application identity the installer does not register
// (ADR 26-12-02-939 §3).
func notify(context.Context, string, string) error { return ErrUnsupported }
