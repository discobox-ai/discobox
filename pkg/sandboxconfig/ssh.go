package sandboxconfig

import "github.com/discobox-ai/discobox/pkg/secretroute"

const (
	SSHDir = "/run/discobox/ssh"
	// SSHIdentitiesFile holds the route grants of the identities the pool
	// authenticates with, and SSHRawIdentitiesFile, one entry for each raw key
	// the box's SSH offers itself, that key's grants on the passthrough hosts
	// it reaches (the pool terminates SSH to any other and never spends a raw
	// key): discobox-ssh-proxy reads both to say why a host has no key.
	SSHIdentitiesFile    = SSHDir + "/identities.json"
	SSHRawIdentitiesFile = SSHDir + "/raw_identities.json"
)

// SourceSSH carries the public parts of the client's SSH configuration for
// an upstream. Endpoint values are present only when they differ from its URL.
type SourceSSH struct {
	Alias      string   `json:"alias"`
	Hostname   string   `json:"hostname,omitempty"`
	Port       int      `json:"port,omitempty"`
	User       string   `json:"user,omitempty"`
	KnownHosts []string `json:"knownHosts,omitempty"`
}

// SSHHostToken is safe as an exact Host or HostName operand and as an
// OpenSSH ProxyCommand hostname expansion.
func SSHHostToken(s string) bool {
	if s == "" || s[0] == '-' {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == ':':
		default:
			return false
		}
	}
	return true
}

// SSHIdentity carries a binding's public key and route grants. RawFile names an
// explicitly granted raw key's file, relative to RawSecretsDir.
type SSHIdentity struct {
	PublicKey string              `json:"publicKey"`
	Grants    []secretroute.Grant `json:"grants,omitempty"`
	RawFile   string              `json:"rawFile,omitempty"`
	BindingID string              `json:"bindingId,omitempty"`
}
