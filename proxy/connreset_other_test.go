//go:build !windows

package proxy

import (
	"errors"
	"syscall"
)

// isConnReset reports whether err is the peer resetting the connection.
func isConnReset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET)
}
