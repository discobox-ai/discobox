package sandboxruntime

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// The pool's SSH CA, and the sandbox's SOCKS credential, reach only an agent that says it takes the SSH part of the document,
// as its identities do: an older agent's decoder refuses a field it does not
// know (ADR 26-12-12-398). Until the poll says, the record's own answer
// stands.
func TestSSHCAIsSentOnlyToAnAgentThatTakesIt(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	doc, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Proxy == nil || doc.Proxy.SSHCA != "" || doc.Proxy.SOCKSCredential != "" {
		t.Fatalf("sent SSH material before the agent said it takes it: %+v", doc.Proxy)
	}
	r.sshIdentitiesTaken.Store("sbx_1", true)
	if doc, err = r.decideRuntimeConfig("sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc.Proxy.SSHCA, "ssh-ed25519 ") {
		t.Fatalf("SSH CA = %q, want the pool's Ed25519 key", doc.Proxy.SSHCA)
	}
	// The sandbox's own SOCKS credential, which the document validates.
	if !sandboxconfig.ValidSOCKSCredential(doc.Proxy.SOCKSCredential) {
		t.Fatalf("SOCKS credential = %q", doc.Proxy.SOCKSCredential)
	}
	if err := doc.Validate(sandboxpath.Paths{}); err != nil {
		t.Fatalf("the document with its SOCKS credential: %v", err)
	}
	// A restarted pool agent has not polled yet: the recorded document,
	// which named the CA, decides.
	r.sshIdentitiesTaken.Delete("sbx_1")
	if again, err := r.decideRuntimeConfig("sbx_1", nil); err != nil || again.Proxy.SSHCA != doc.Proxy.SSHCA {
		t.Fatalf("before the poll: %q, %v", again.Proxy.SSHCA, err)
	}
	r.sshIdentitiesTaken.Store("sbx_1", false)
	if doc, err = r.decideRuntimeConfig("sbx_1", nil); err != nil || doc.Proxy.SSHCA != "" || doc.Proxy.SOCKSCredential != "" {
		t.Fatalf("kept sending SSH material to an agent that does not take it: %+v, %v", doc.Proxy, err)
	}
}

// A raw SSH key's routes reach the box on its passthrough hosts alone, and
// a change to those hosts is a new revision of its document, which the next
// status poll delivers (ConvergeRuntimeConfig decides again on every poll):
// the box's hint follows the egress policy without a delivery of its own.
func TestARawKeysRoutesFollowThePassthroughHosts(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	r.sshIdentitiesTaken.Store("sbx_1", true)
	grants := map[string][]secretroute.Grant{"RAW": {{Lists: [][]secretroute.Route{{{Hosts: []string{"pass.example"}, SSH: &secretroute.SSH{}}}}}}}
	ssh := map[string]sandboxconfig.SSHIdentity{"RAW": {PublicKey: "ssh-ed25519 RAW", BindingID: "sbd_raw", RawFile: "DEPLOY_KEY"}}
	if err := proxyagent.UpdateSandboxPolicy(context.Background(), r.root, r.projectID, r.poolID, "sbx_1", proxyagent.SandboxPolicy{Sentinels: &proxyagent.SandboxSentinels{Grants: grants, SSH: ssh}}); err != nil {
		t.Fatal(err)
	}
	routed := func(doc sandboxconfig.RuntimeConfig) bool {
		for _, grant := range doc.SSHIdentities["sbd_raw"].Grants {
			for _, list := range grant.Lists {
				for _, route := range list {
					if slices.Contains(route.Hosts, "pass.example") {
						return true
					}
				}
			}
		}
		return false
	}
	before, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if routed(before) {
		t.Fatalf("a raw key routed to a host the pool terminates: %+v", before.SSHIdentities)
	}
	if err := proxyagent.UpdateSandboxPolicy(context.Background(), r.root, r.projectID, r.poolID, "sbx_1", proxyagent.SandboxPolicy{Egress: new(egress.Policy{Passthrough: []string{"pass.example"}})}); err != nil {
		t.Fatal(err)
	}
	after, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !routed(after) || after.Revision != before.Revision+1 {
		t.Fatalf("after the host became passthrough: revision %d (was %d), identities %+v", after.Revision, before.Revision, after.SSHIdentities)
	}
}

// The record leaves the SOCKS credential out, so a credential that changed
// with nothing else (the pool's credential key replaced) would never reach a
// running box, and every SOCKS connect of its would be refused. The record's
// digest of it makes the change a new revision, which the next poll delivers.
func TestAReplacedSOCKSCredentialKeyIsANewRevision(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	r.sshIdentitiesTaken.Store("sbx_1", true)
	before, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := r.decideRuntimeConfig("sbx_1", nil); err != nil || again.Revision != before.Revision {
		t.Fatalf("deciding again with nothing changed: revision %d (was %d), %v", again.Revision, before.Revision, err)
	}
	var keys []string
	if err := filepath.WalkDir(r.root.Dir(), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "socks-credential.key" {
			keys = append(keys, path)
		}
		return err
	}); err != nil || len(keys) != 1 {
		t.Fatalf("the pool's SOCKS credential key: %v, %v", keys, err)
	}
	if err := os.Remove(keys[0]); err != nil {
		t.Fatal(err)
	}
	after, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if after.Proxy.SOCKSCredential == before.Proxy.SOCKSCredential || after.Revision != before.Revision+1 {
		t.Fatalf("after the key was replaced: revision %d (was %d), credential changed %v", after.Revision, before.Revision, after.Proxy.SOCKSCredential != before.Proxy.SOCKSCredential)
	}
	record, err := os.ReadFile(r.runtimeConfigRecordPath("sbx_1"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(record), after.Proxy.SOCKSCredential) {
		t.Fatal("the pool's record holds the SOCKS credential itself")
	}
}
