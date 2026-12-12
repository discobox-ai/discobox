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
// 26-12-02-744 §§2, 5). A document with no CA writes the file empty, so a
// CA the pool no longer sends is not left trusted.
func TestSSHFilesTrustThePoolsCAForEveryHost(t *testing.T) {
	dir := t.TempDir()
	doc := sandboxconfig.RuntimeConfig{
		Proxy: &sandboxconfig.RuntimeProxy{SSHCA: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPool pool-ca\n"},
		SSHIdentities: map[string]sandboxconfig.SSHIdentity{
			"pool": {PublicKey: "public", Grants: []secretroute.Grant{{Lists: [][]secretroute.Route{{{Hosts: []string{"git.example"}, SSH: &secretroute.SSH{}}}}}}},
			"raw":  {PublicKey: "public", RawFile: "DEPLOY_KEY"},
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
	if !strings.Contains(got["identities.conf"], "IdentityFile "+filepath.Join(sandboxconfig.RawSecretsDir, "DEPLOY_KEY")) {
		t.Fatalf("identities.conf = %q, want the raw key file", got["identities.conf"])
	}
	doc.Proxy = nil
	if got := files(doc); got["ca_known_hosts"] != "" {
		t.Fatalf("ca_known_hosts without a CA = %q", got["ca_known_hosts"])
	}
}

// The sources' SSH aliases and the host keys the client knows for them are
// written with the other SSH files, by the intake alone (ADR 26-12-02-744 §3).
// What is not a plain token, or not one known_hosts line, is left out.
func TestSSHFilesCarryTheSourcesAliasesAndHostKeys(t *testing.T) {
	const key = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	ops, err := sshFiles(t.TempDir(), sandboxconfig.RuntimeConfig{}, []sandboxconfig.Source{
		{SSH: &sandboxconfig.SourceSSH{Alias: "work-gh", Hostname: "github.com", Port: 2222, User: "git", KnownHosts: []string{key, "not a key", key + "\nHost *"}}},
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
