package desktop

import (
	"fmt"
	"net"
	"strings"
)

type accessPolicy struct {
	// hosts are names answered for besides localhost and IP addresses,
	// lower case, without a port.
	hosts map[string]bool
}

func newAccessPolicy(extra []string) accessPolicy {
	hosts := map[string]bool{}
	for _, host := range extra {
		host = strings.ToLower(strings.TrimSpace(host))
		if host != "" {
			hosts[host] = true
		}
	}
	return accessPolicy{hosts: hosts}
}

func (p accessPolicy) allowedHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	if host == "" {
		return false
	}
	if host == "localhost" || p.hosts[host] {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil
}

// splitHostPort is net.SplitHostPort with an error that names the setting.
func splitHostPort(address string) (string, string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", "", fmt.Errorf("desktop: stream address %q: %w", address, err)
	}
	return host, port, nil
}
