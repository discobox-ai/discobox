package sandboxconfig

import "github.com/discobox-ai/discobox/pkg/secretroute"

const (
	SSHDir = "/run/discobox/ssh"
	// SSHIdentitiesFile holds the route grants of the identities the pool
	// authenticates with, and SSHRawIdentitiesFile, one entry for each raw key
	// the box's SSH offers itself, that key's grants on the passthrough hosts
	// it reaches (the pool terminates SSH to any other and never spends a raw
	// key): discobox-ssh-proxy reads both to say why a host has no key.
	SSHIdentitiesFile = SSHDir + "/identities.json"
	// SOCKSCredentialName is the proxy material's file holding the
	// sandbox's SOCKS credential, readable by the box's user alone, and
	// SOCKSCredentialFile where it is: discobox-ssh-proxy presents it on the
	// SOCKS connects it opens to the pool (ADR 26-12-12-398 §5).
	SOCKSCredentialName  = "socks-credential" //nolint:gosec // G101: a file name, not a credential.
	SOCKSCredentialFile  = SandboxConfigDir + "/proxy/" + SOCKSCredentialName
	SSHRawIdentitiesFile = SSHDir + "/raw_identities.json"
	// SSHEgressDir is the directory only the box's user may enter, and
	// SSHEgressSocket the Unix socket in it where the egress bridge also
	// listens for discobox-ssh-proxy alone: the only way the SOCKS credential
	// reaches the bridge. Sent to the loopback port instead, the credential would
	// cross a loopback that a nested container started with the host's
	// network shares and can capture (ADR 26-12-12-398 §5).
	SSHEgressDir    = "/run/discobox/ssh-egress"
	SSHEgressSocket = SSHEgressDir + "/socks.sock"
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
