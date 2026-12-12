package intake

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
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
		ops, err := sshFiles(dir, t.TempDir(), doc, nil)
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
	ops, err := sshFiles(t.TempDir(), t.TempDir(), sandboxconfig.RuntimeConfig{}, []sandboxconfig.Source{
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

// The certificate the box's SSH signs in to the pool with is named only for
// a connection to the pool, from the proxy material, so a server the box
// dials directly never gets a signature to relay (ADR 26-12-12-398 §5); every
// host keeps the raw keys and OpenSSH's own defaults. A document without a
// certificate names none.
func TestSSHFilesOfferTheSandboxCertificateOnlyToThePool(t *testing.T) {
	proxyDir := t.TempDir()
	doc := sandboxconfig.RuntimeConfig{
		Proxy: &sandboxconfig.RuntimeProxy{SSHCA: "ca", SSHClientCert: "cert", SSHClientKey: "key"},
		SSHIdentities: map[string]sandboxconfig.SSHIdentity{
			"raw": {PublicKey: "public", RawFile: "DEPLOY_KEY"},
		},
	}
	files := func() map[string]string {
		t.Helper()
		ops, err := sshFiles(t.TempDir(), proxyDir, doc, nil)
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
	// The certificate only where ssh-proxy.conf matches a connection to the
	// pool, never in the block every host reads.
	if want := "    IdentityFile " + filepath.Join(proxyDir, sshClientKeyFile) + "\n    CertificateFile " + filepath.Join(proxyDir, sshClientCertFile) + "\n"; got["pool_identity.conf"] != want {
		t.Fatalf("pool_identity.conf = %q, want %q", got["pool_identity.conf"], want)
	}
	// Every host: the raw keys, then OpenSSH's own defaults, which naming
	// any IdentityFile would otherwise turn off.
	want := "Host *\n    IdentityFile " + filepath.Join(sandboxconfig.RawSecretsDir, "DEPLOY_KEY") + "\n" +
		"    IdentityFile ~/.ssh/id_rsa\n    IdentityFile ~/.ssh/id_ecdsa\n    IdentityFile ~/.ssh/id_ecdsa_sk\n    IdentityFile ~/.ssh/id_ed25519\n    IdentityFile ~/.ssh/id_ed25519_sk\n"
	if got["identities.conf"] != want {
		t.Fatalf("identities.conf = %q, want %q", got["identities.conf"], want)
	}
	doc.Proxy.SSHClientCert, doc.Proxy.SSHClientKey = "", ""
	if got := files(); got["pool_identity.conf"] != "" || strings.Contains(got["identities.conf"], sshClientKeyFile) {
		t.Fatalf("offers a certificate there is none of: %q, %q", got["pool_identity.conf"], got["identities.conf"])
	}
}

// The SSH certificate's key is written with the proxy material for the box's
// user alone, and its certificate beside it: a build step or nested container
// reaching the pool as the box holds nothing to prove itself with (ADR
// 26-12-12-398 §5). A document without one removes both.
func TestProxyFilesHoldTheSSHCertificateKeyForTheBoxUser(t *testing.T) {
	dir := t.TempDir()
	user := &FileOwner{UID: 1000, GID: 1000}
	proxy := &sandboxconfig.RuntimeProxy{SSHCA: "ca", SSHClientCert: "cert", SSHClientKey: "key"}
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
	key, cert := files[sshClientKeyFile], files[sshClientCertFile]
	if key.remove || string(key.data) != "key" || key.mode != 0o600 || key.owner != user {
		t.Fatalf("key file = %+v, want the key, 0600, the box user's", key)
	}
	if cert.remove || string(cert.data) != "cert" || cert.mode != 0o644 {
		t.Fatalf("certificate file = %+v", cert)
	}
	if files[clientKeyFile].owner != nil {
		t.Fatal("the mTLS client key was handed to the box user")
	}
	proxy.SSHClientCert, proxy.SSHClientKey = "", ""
	files = byName()
	if !files[sshClientKeyFile].remove || !files[sshClientCertFile].remove {
		t.Fatal("the SSH certificate files were kept without a certificate")
	}
}
