package secretroute

import (
	"net"
	"slices"
	"strconv"

	"github.com/discobox-ai/discobox/pkg/hostscope"
)

// decideSSH allows SSH user authentication to host:port only when every list
// has an ssh=auth route naming the host and opening the port: an HTTP route
// never allows it. Decide has refused a credential with no lists already.
func decideSSH(lists [][]Route, host string, port int) (bool, string) {
	host = hostscope.Normalize(host)
	for _, routes := range lists {
		open := false
		for _, route := range routes {
			if route.SSH == nil {
				continue
			}
			if _, ok := hostScore(route.Hosts, host); ok && slices.Contains(route.SSH.PortList(), port) {
				open = true
				break
			}
		}
		if !open {
			return false, "this credential has no SSH route to " + Safe(net.JoinHostPort(host, strconv.Itoa(port)))
		}
	}
	return true, ""
}
