package secretroute

import "github.com/discobox-ai/discobox/pkg/hostscope"

// decideSSH allows SSH user authentication to host only when every list has
// an ssh=auth route naming it: an HTTP route never allows it. Decide has
// refused a credential with no lists already.
func decideSSH(lists [][]Route, host string) (bool, string) {
	host = hostscope.Normalize(host)
	for _, routes := range lists {
		open := false
		for _, route := range routes {
			if route.SSH == nil {
				continue
			}
			if _, ok := hostScore(route.Hosts, host); ok {
				open = true
				break
			}
		}
		if !open {
			return false, "this credential has no SSH route to " + Safe(host)
		}
	}
	return true, ""
}
