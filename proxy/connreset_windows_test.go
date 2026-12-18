package proxy

import (
	"errors"
	"syscall"
)

// isConnReset reports whether err is the peer resetting the connection, which
// Windows reports as WSAECONNRESET or WSAECONNABORTED rather than ECONNRESET.
func isConnReset(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) || errors.Is(err, syscall.WSAECONNABORTED)
}
