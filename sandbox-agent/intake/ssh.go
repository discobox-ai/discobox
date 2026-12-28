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
// 26-12-12-398 §§2, 5); the route hosts of the identities the pool holds for
// it, and apart from them each raw key's, which the pool gives on passthrough
// hosts alone, the only ones a raw key reaches, so discobox-ssh-proxy can say
// when there is no key for a host and that a raw one works only on a
// passthrough host (§8); and the raw key files its SSH offers itself, each
// for those hosts alone (§7) — and what the
// bootstrap's sources carry (§3): each SSH alias's Host block, and the host
// keys the client knows for it.
func sshFiles(dir string, doc sandboxconfig.RuntimeConfig, sources []sandboxconfig.Source) ([]op, error) {
	identities := doc.SSHIdentities
	var authority string
	if doc.Proxy != nil && doc.Proxy.SSHCA != "" {
		authority = "@cert-authority * " + strings.TrimSpace(doc.Proxy.SSHCA) + "\n"
	}
	var grants []secretroute.Grant
	rawGrants := [][]secretroute.Grant{}
	// The config names no identity for the pool: the box proves itself on
	// the SOCKS connect, not in SSH (§5). A raw key is named in a Match host
	// block for its own route hosts, matched after a source alias's HostName
	// (sources.conf, read first), so a destination outside them keeps
	// OpenSSH's default keys, which naming any IdentityFile turns off.
	var config strings.Builder
	for _, handle := range slices.Sorted(maps.Keys(identities)) {
		identity := identities[handle]
		if identity.RawFile == "" {
			grants = append(grants, identity.Grants...)
			continue
		}
		rawGrants = append(rawGrants, identity.Grants)
		patterns := sshHostPatterns(identity.Grants)
		if name := identity.RawFile; sandboxconfig.SSHHostToken(name) && len(patterns) > 0 {
			fmt.Fprintf(&config, "Match host %s\n    IdentityFile %s\n", strings.Join(patterns, ","), filepath.Join(sandboxconfig.RawSecretsDir, name))
		}
	}
	hints, err := json.Marshal(grants)
	if err != nil {
		return nil, err
	}
	rawHints, err := json.Marshal(rawGrants)
	if err != nil {
		return nil, err
	}
	sourcesConf, knownHosts := sourceSSHFiles(sources)
	return []op{
		{path: filepath.Join(dir, "ca_known_hosts"), data: []byte(authority), mode: 0o644},
		{path: filepath.Join(dir, "known_hosts"), data: []byte(knownHosts), mode: 0o644},
		{path: filepath.Join(dir, "sources.conf"), data: []byte(sourcesConf), mode: 0o644},
		{path: filepath.Join(dir, "identities.json"), data: hints, mode: 0o644},
		{path: filepath.Join(dir, "raw_identities.json"), data: rawHints, mode: 0o644},
		{path: filepath.Join(dir, "identities.conf"), data: []byte(config.String()), mode: 0o644},
	}, nil
}

// sshHostPatterns are the hosts of grants' SSH routes as OpenSSH host
// patterns, sorted and each once. A route host is a name, `*.suffix` or `*`,
// each already a pattern; one that is not a plain host token is left out.
func sshHostPatterns(grants []secretroute.Grant) []string {
	var patterns []string
	for _, grant := range grants {
		for _, list := range grant.Lists {
			for _, route := range list {
				if route.SSH == nil {
					continue
				}
				for _, host := range route.Hosts {
					if name := strings.TrimPrefix(host, "*."); host == "*" || sandboxconfig.SSHHostToken(name) {
						patterns = append(patterns, host)
					}
				}
			}
		}
	}
	slices.Sort(patterns)
	return slices.Compact(patterns)
}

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
