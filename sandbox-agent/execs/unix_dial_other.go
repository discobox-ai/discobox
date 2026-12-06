//go:build !linux

package execs

import (
	"context"
	"errors"
	"net"
)

// DialUnix inherits the agent's identity on platforms with a single sandbox account.
func DialUnix(ctx context.Context, _ *User, path string) (*net.UnixConn, error) {
	return dialUnix(ctx, path)
}

func RunUnixDialHelper(string) error {
	return errors.New("Unix socket dial helper is only used on Linux")
}
