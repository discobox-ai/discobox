package execs

import (
	"context"
	"fmt"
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
	socket, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("unix dial returned %T", conn)
	}
	return socket, nil
}
