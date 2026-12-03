package dockerworker

import "github.com/moby/moby/client"

// NewDockerClientForHost builds a Docker API client for a daemon at a host
// URL such as unix:///path, for tests that reach a daemon directly rather
// than through a driver's lease.
func NewDockerClientForHost(host string) (*client.Client, error) {
	return client.New(client.WithHost(host))
}
