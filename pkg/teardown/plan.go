// Package teardown defines the offline uninstall exchange between the CLI and
// its staged server.
package teardown

const Capability = "teardown-v1"

type Plan struct {
	DataDir  string `json:"dataDir"`
	Database string `json:"database"`
	Pools    []Pool `json:"pools"`
}

type Pool struct {
	ID         string `json:"id"`
	ProjectID  string `json:"projectId"`
	Name       string `json:"name"`
	ProviderID string `json:"providerId"`
	Provider   string `json:"provider"`
	Daemon     string `json:"daemon,omitempty"`
	Boxes      int64  `json:"boxes"`
	LocalVM    bool   `json:"localVM,omitempty"`
}

type Result struct {
	Removed []Pool `json:"removed"`
	Left    []Pool `json:"left"`
}
