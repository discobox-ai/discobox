package execs

import (
	"context"
	"net"
)

// UnixDialCommand is the agent's private Unix socket dial helper.
const UnixDialCommand = "unix-dial"

func dialUnix(ctx context.Context, path string) (*net.UnixConn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	return conn.(*net.UnixConn), nil
}
