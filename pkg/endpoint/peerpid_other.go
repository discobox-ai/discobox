//go:build !linux && !darwin && !windows

package endpoint

import "net"

func peerPID(net.Conn) (int, bool) { return 0, false }
