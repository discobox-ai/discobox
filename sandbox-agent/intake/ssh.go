package intake

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"golang.org/x/crypto/ssh"
)

// sshFiles are the box's SSH client files, every one of /run/discobox/ssh:
// what the document decides — the pool's SSH CA, trusted for every host (ADR
// 26-12-12-398 §§2, 5); the certificate the box's SSH signs in to the pool
// with (§5), offered first from the proxy material; the route hosts of the
// identities the pool holds for it, and apart from them each raw key's, which
// the pool gives on passthrough hosts alone, the only ones a raw key reaches,
// so discobox-ssh-proxy can say when there is no key for a host and that a
// raw one works only on a passthrough host (§8); and the raw key files its SSH
// offers itself (§7) — and what the
// bootstrap's sources carry (§3): each SSH alias's Host block, and the host
// keys the client knows for it.
func sshFiles(dir, proxyDir string, doc sandboxconfig.RuntimeConfig, sources []sandboxconfig.Source) ([]op, error) {
	identities := doc.SSHIdentities
	var authority string
	if doc.Proxy != nil && doc.Proxy.SSHCA != "" {
		authority = "@cert-authority * " + strings.TrimSpace(doc.Proxy.SSHCA) + "\n"
	}
	var grants []secretroute.Grant
	rawGrants := [][]secretroute.Grant{}
	var files []string
	for _, handle := range slices.Sorted(maps.Keys(identities)) {
		identity := identities[handle]
		if identity.RawFile == "" {
			grants = append(grants, identity.Grants...)
			continue
		}
		rawGrants = append(rawGrants, identity.Grants)
		if name := identity.RawFile; sandboxconfig.SSHHostToken(name) {
			files = append(files, filepath.Join(sandboxconfig.RawSecretsDir, name))
		}
	}
	slices.Sort(files)
	hints, err := json.Marshal(grants)
	if err != nil {
		return nil, err
	}
	rawHints, err := json.Marshal(rawGrants)
	if err != nil {
		return nil, err
	}
	// The certificate the box's SSH proves itself to the pool with, which
	// the proxy material holds (proxyFiles), is named only in the block
	// ssh-proxy.conf matches for a connection discobox-ssh-proxy sends to
	// the pool, and offered first there: a server the box dials directly (a
	// nested container) never gets a signature it could relay to the pool
	// as the box (§5).
	var poolIdentity strings.Builder
	if doc.Proxy != nil && doc.Proxy.SSHClientCert != "" {
		fmt.Fprintf(&poolIdentity, "    IdentityFile %s\n    CertificateFile %s\n", filepath.Join(proxyDir, sshClientKeyFile), filepath.Join(proxyDir, sshClientCertFile))
	}
	// Then the raw keys, and then OpenSSH's own default keys, named here
	// because naming any IdentityFile turns them off: a key the box's user
	// made keeps working to a nested container or a passthrough host (§7).
	var config strings.Builder
	config.WriteString("Host *\n")
	for _, file := range slices.Compact(files) {
		fmt.Fprintf(&config, "    IdentityFile %s\n", file)
	}
	for _, name := range defaultSSHIdentities {
		fmt.Fprintf(&config, "    IdentityFile ~/.ssh/%s\n", name)
	}
	sourcesConf, knownHosts := sourceSSHFiles(sources)
	return []op{
		{path: filepath.Join(dir, "ca_known_hosts"), data: []byte(authority), mode: 0o644},
		{path: filepath.Join(dir, "known_hosts"), data: []byte(knownHosts), mode: 0o644},
		{path: filepath.Join(dir, "sources.conf"), data: []byte(sourcesConf), mode: 0o644},
		{path: filepath.Join(dir, "identities.json"), data: hints, mode: 0o644},
		{path: filepath.Join(dir, "raw_identities.json"), data: rawHints, mode: 0o644},
		{path: filepath.Join(dir, "pool_identity.conf"), data: []byte(poolIdentity.String()), mode: 0o644},
		{path: filepath.Join(dir, "identities.conf"), data: []byte(config.String()), mode: 0o644},
	}, nil
}

// defaultSSHIdentities are the key files OpenSSH offers when no IdentityFile
// is configured, in its order (ssh_config(5), IdentityFile).
var defaultSSHIdentities = []string{"id_rsa", "id_ecdsa", "id_ecdsa_sk", "id_ed25519", "id_ed25519_sk"}

// plainKnownHostsLine reports whether line is one known_hosts entry for named
// hosts alone, as ssh-keygen -F prints one: no @cert-authority or @revoked
// marker, which would make the client's line trust a CA or revoke a key for
// every host it matches, and no host pattern (*, ?, !), which would make its
// key good for hosts it never named. A hashed host is a name.
func plainKnownHostsLine(line string) bool {
	if strings.ContainsAny(line, "\r\n\x00") {
		return false
	}
	marker, hosts, _, _, rest, err := ssh.ParseKnownHosts([]byte(line))
	if err != nil || marker != "" || len(bytes.TrimSpace(rest)) != 0 || len(hosts) == 0 {
		return false
	}
	for _, host := range hosts {
		if !strings.HasPrefix(host, "|") && strings.ContainsAny(host, "*?!") {
			return false
		}
	}
	return true
}

// sourceSSHFiles renders the sources' SSH aliases as ssh_config Host blocks,
// and the host keys the client knows for them as known_hosts lines. An alias
// or a value that is not a plain host token is left out, as is a line that is
// not one known_hosts entry: the bootstrap is the client's.
func sourceSSHFiles(sources []sandboxconfig.Source) (config, knownHosts string) {
	var b strings.Builder
	var keys []string
	seen := make(map[string]bool)
	for _, source := range sources {
		meta := source.SSH
		if meta == nil || !sandboxconfig.SSHHostToken(meta.Alias) {
			continue
		}
		hasKey := false
		for _, line := range meta.KnownHosts {
			if plainKnownHostsLine(line) {
				keys = append(keys, line)
				hasKey = true
			}
		}
		alias := strings.ToLower(meta.Alias)
		if seen[alias] {
			continue
		}
		seen[alias] = true
		fmt.Fprintf(&b, "Host %s\n", alias)
		if sandboxconfig.SSHHostToken(meta.Hostname) {
			fmt.Fprintf(&b, "    HostName %s\n", meta.Hostname)
		}
		if meta.Port > 0 && meta.Port <= 65535 {
			fmt.Fprintf(&b, "    Port %d\n", meta.Port)
		}
		if sandboxconfig.SSHHostToken(meta.User) {
			fmt.Fprintf(&b, "    User %s\n", meta.User)
		}
		if hasKey {
			b.WriteString("    StrictHostKeyChecking yes\n")
		}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	if len(keys) > 0 {
		knownHosts = strings.Join(keys, "\n") + "\n"
	}
	return b.String(), knownHosts
}
