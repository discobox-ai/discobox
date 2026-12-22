package intake

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy/bridge"
)

// The box trusts the pool's SSH CA for every host, which is how its SSH
// accepts the certificates of the sessions the pool terminates (ADR
// 26-12-12-398 §§2, 5). A document with no CA writes the file empty, so a
// CA the pool no longer sends is not left trusted.
func TestSSHFilesTrustThePoolsCAForEveryHost(t *testing.T) {
	dir := t.TempDir()
	doc := sandboxconfig.RuntimeConfig{
		Proxy: &sandboxconfig.RuntimeProxy{SSHCA: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPool pool-ca\n"},
		SSHIdentities: map[string]sandboxconfig.SSHIdentity{
			"pool": {PublicKey: "public", Grants: []secretroute.Grant{{Lists: [][]secretroute.Route{{{Hosts: []string{"git.example"}, SSH: &secretroute.SSH{}}}}}}},
			"raw":  {PublicKey: "public", RawFile: "DEPLOY_KEY", Grants: []secretroute.Grant{{Lists: [][]secretroute.Route{{{Hosts: []string{"raw.example"}, SSH: &secretroute.SSH{}}}}}}},
		},
	}
	files := func(doc sandboxconfig.RuntimeConfig) map[string]string {
		t.Helper()
		ops, err := sshFiles(dir, doc, nil)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, op := range ops {
			out[filepath.Base(op.path)] = string(op.data)
		}
		return out
	}
	got := files(doc)
	if want := "@cert-authority * ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPool pool-ca\n"; got["ca_known_hosts"] != want {
		t.Fatalf("ca_known_hosts = %q, want %q", got["ca_known_hosts"], want)
	}
	if !strings.Contains(got["identities.json"], "git.example") {
		t.Fatalf("identities.json = %q, want the pool identity's route host", got["identities.json"])
	}
	// A raw key's routes are hinted apart, one entry for each raw key: the
	// pool never spends it.
	if strings.Contains(got["identities.json"], "raw.example") || !strings.HasPrefix(got["raw_identities.json"], "[[") || !strings.Contains(got["raw_identities.json"], "raw.example") {
		t.Fatalf("identities.json = %q, raw_identities.json = %q, want the raw key's route host in the second alone, in its own entry", got["identities.json"], got["raw_identities.json"])
	}
	if !strings.Contains(got["identities.conf"], "IdentityFile "+filepath.Join(sandboxconfig.RawSecretsDir, "DEPLOY_KEY")) {
		t.Fatalf("identities.conf = %q, want the raw key file", got["identities.conf"])
	}
	doc.Proxy = nil
	if got := files(doc); got["ca_known_hosts"] != "" {
		t.Fatalf("ca_known_hosts without a CA = %q", got["ca_known_hosts"])
	}
}

// The sources' SSH aliases and the host keys the client knows for them are
// written with the other SSH files, by the intake alone (ADR 26-12-12-398 §3).
// What is not a plain token, or not one known_hosts line for named hosts
// alone (a marker or a host pattern would trust a key beyond the host the
// client named), is left out.
func TestSSHFilesCarryTheSourcesAliasesAndHostKeys(t *testing.T) {
	const key = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	ops, err := sshFiles(t.TempDir(), sandboxconfig.RuntimeConfig{}, []sandboxconfig.Source{
		{SSH: &sandboxconfig.SourceSSH{Alias: "work-gh", Hostname: "github.com", Port: 2222, User: "git", KnownHosts: []string{
			key, "not a key", key + "\nHost *",
			"@cert-authority " + key, "@revoked " + key,
			"* ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl",
			"github.com,*.example ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl",
			"!github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl",
		}}},
		{SSH: &sandboxconfig.SourceSSH{Alias: "bad alias"}},
		{SSH: &sandboxconfig.SourceSSH{Alias: "WORK-GH"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, op := range ops {
		got[filepath.Base(op.path)] = string(op.data)
	}
	if want := "Host work-gh\n    HostName github.com\n    Port 2222\n    User git\n    StrictHostKeyChecking yes\n"; got["sources.conf"] != want {
		t.Fatalf("sources.conf = %q, want %q", got["sources.conf"], want)
	}
	if got["known_hosts"] != key+"\n" {
		t.Fatalf("known_hosts = %q", got["known_hosts"])
	}
}

// The box's SSH config names no identity for the pool, which the box proves
// itself to on the SOCKS connect (ADR 26-12-12-398 §5), and names a raw key
// only in a Match host block for its own SSH route hosts, so every other host keeps
// OpenSSH's default keys. A raw key routed nowhere it reaches is named
// nowhere, and a document with no raw key names nothing.
func TestSSHFilesNameARawKeyOnlyForItsRouteHosts(t *testing.T) {
	route := func(hosts ...string) []secretroute.Grant {
		return []secretroute.Grant{{Lists: [][]secretroute.Route{{{Hosts: hosts, SSH: &secretroute.SSH{}}, {Hosts: []string{"http.example"}}}}}}
	}
	doc := sandboxconfig.RuntimeConfig{
		Proxy: &sandboxconfig.RuntimeProxy{SSHCA: "ca", SOCKSCredential: "credential"},
		SSHIdentities: map[string]sandboxconfig.SSHIdentity{
			"a": {PublicKey: "public", RawFile: "DEPLOY_KEY", Grants: route("git.example", "*.corp.example", "git.example", "bad host")},
			"b": {PublicKey: "public", RawFile: "NOWHERE_KEY"},
			"c": {PublicKey: "public", Grants: route("pool.example")},
		},
	}
	files := func() map[string]string {
		t.Helper()
		ops, err := sshFiles(t.TempDir(), doc, nil)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, op := range ops {
			out[filepath.Base(op.path)] = string(op.data)
		}
		return out
	}
	got := files()
	want := "Match host *.corp.example,git.example\n    IdentityFile " + filepath.Join(sandboxconfig.RawSecretsDir, "DEPLOY_KEY") + "\n"
	if got["identities.conf"] != want {
		t.Fatalf("identities.conf = %q, want %q", got["identities.conf"], want)
	}
	if _, ok := got["pool_identity.conf"]; ok {
		t.Fatal("a pool identity file is written")
	}
	// A route the pool kept wide, where a passthrough entry is no route
	// host (`git.*`), is still the key's own: it is named there, `*` for
	// every host, and nowhere wider than its binding reaches.
	doc.SSHIdentities["a"] = sandboxconfig.SSHIdentity{PublicKey: "public", RawFile: "DEPLOY_KEY", Grants: route("*")}
	if got := files(); got["identities.conf"] != "Match host *\n    IdentityFile "+filepath.Join(sandboxconfig.RawSecretsDir, "DEPLOY_KEY")+"\n" {
		t.Fatalf("identities.conf for a route of every host = %q", got["identities.conf"])
	}
	doc.SSHIdentities = map[string]sandboxconfig.SSHIdentity{"c": doc.SSHIdentities["c"]}
	if got := files(); got["identities.conf"] != "" {
		t.Fatalf("identities.conf without a raw key = %q, want nothing named", got["identities.conf"])
	}
}

// The SOCKS credential is written with the proxy material for the box's user
// alone: a build step or nested container reaching the pool as the box holds
// nothing to prove itself with (ADR 26-12-12-398 §5). A document without one
// removes it.
func TestProxyFilesHoldTheSOCKSCredentialForTheBoxUser(t *testing.T) {
	dir := t.TempDir()
	user := &FileOwner{UID: 1000, GID: 1000}
	proxy := &sandboxconfig.RuntimeProxy{SSHCA: "ca", SOCKSCredential: "credential"}
	byName := func() map[string]op {
		t.Helper()
		ops, err := proxyFiles(dir, nil, proxy, user)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]op{}
		for _, op := range ops {
			out[filepath.Base(op.path)] = op
		}
		return out
	}
	files := byName()
	credential := files[sandboxconfig.SOCKSCredentialName]
	if credential.remove || string(credential.data) != "credential" || credential.mode != 0o600 || credential.owner != user {
		t.Fatalf("credential file = %+v, want the credential, 0600, the box user's", credential)
	}
	if filepath.Join(dir, sandboxconfig.SOCKSCredentialName) != credential.path {
		t.Fatalf("credential at %s", credential.path)
	}
	if files[clientKeyFile].owner != nil {
		t.Fatal("the mTLS client key was handed to the box user")
	}
	proxy.SOCKSCredential = ""
	if files = byName(); !files[sandboxconfig.SOCKSCredentialName].remove {
		t.Fatal("the SOCKS credential was kept without one")
	}
}

// The egress bridge serves discobox-ssh-proxy a socket the box's user owns,
// the only way the SOCKS credential reaches the bridge (ADR 26-12-12-398
// §5); no other bridge serves one, and a box with no user has none.
func TestEgressBridgeServesTheSSHPersonalityASocketForTheBoxUser(t *testing.T) {
	pool := &sandboxconfig.PoolEndpoints{Proxy: "https://pool.example:8443", BuildKit: "https://pool.example:8444"}
	bridges := func(user *FileOwner) map[string]bridge.File {
		t.Helper()
		ops, err := proxyFiles(t.TempDir(), pool, &sandboxconfig.RuntimeProxy{}, user)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bridge.File{}
		for _, op := range ops {
			if strings.HasSuffix(op.path, ".json") && !op.remove {
				var file bridge.File
				if err := json.Unmarshal(op.data, &file); err == nil && file.UpstreamURL != "" {
					out[filepath.Base(op.path)] = file
				}
			}
		}
		return out
	}
	files := bridges(&FileOwner{UID: 1000, GID: 1001})
	if len(files) < 3 {
		t.Fatalf("bridges = %v, want the egress, nested-Docker and BuildKit ones", files)
	}
	for name, file := range files {
		switch {
		case name == egressBridgeFile:
			want := bridge.Socket{Path: sandboxconfig.SSHEgressSocket, UID: 1000, GID: 1001}
			if file.SSHSocket == nil || *file.SSHSocket != want {
				t.Fatalf("egress bridge socket = %+v, want %+v", file.SSHSocket, want)
			}
		case file.SSHSocket != nil:
			t.Fatalf("%s serves the SSH personality a socket", name)
		}
	}
	if file := bridges(nil)[egressBridgeFile]; file.SSHSocket != nil {
		t.Fatalf("a box with no user is served a socket: %+v", file.SSHSocket)
	}
}
