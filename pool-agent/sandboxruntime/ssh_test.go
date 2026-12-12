package sandboxruntime

import (
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/proxy/egress"
	"golang.org/x/crypto/ssh"
)

// The pool's SSH CA, and the SSH certificate it issued the sandbox with its
// key, reach only an agent that says it takes the SSH part of the document,
// as its identities do: an older agent's decoder refuses a field it does not
// know (ADR 26-12-12-398). Until the poll says, the record's own answer
// stands.
func TestSSHCAIsSentOnlyToAnAgentThatTakesIt(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	doc, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Proxy == nil || doc.Proxy.SSHCA != "" || doc.Proxy.SSHClientCert != "" || doc.Proxy.SSHClientKey != "" {
		t.Fatalf("sent SSH material before the agent said it takes it: %+v", doc.Proxy)
	}
	r.sshIdentitiesTaken.Store("sbx_1", true)
	if doc, err = r.decideRuntimeConfig("sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc.Proxy.SSHCA, "ssh-ed25519 ") {
		t.Fatalf("SSH CA = %q, want the pool's Ed25519 key", doc.Proxy.SSHCA)
	}
	// The sandbox's own certificate, for it alone, which the document
	// validates against the CA it carries.
	public, _, _, _, err := ssh.ParseAuthorizedKey([]byte(doc.Proxy.SSHClientCert))
	if err != nil {
		t.Fatal(err)
	}
	if cert, ok := public.(*ssh.Certificate); !ok || cert.CertType != ssh.UserCert || len(cert.ValidPrincipals) != 1 || cert.ValidPrincipals[0] != "sbx_1" {
		t.Fatalf("SSH certificate = %+v, want a user certificate for sbx_1 alone", public)
	}
	if err := doc.Validate(sandboxpath.Paths{}); err != nil {
		t.Fatalf("the document with its SSH certificate: %v", err)
	}
	// A restarted pool agent has not polled yet: the recorded document,
	// which named the CA, decides.
	r.sshIdentitiesTaken.Delete("sbx_1")
	if again, err := r.decideRuntimeConfig("sbx_1", nil); err != nil || again.Proxy.SSHCA != doc.Proxy.SSHCA {
		t.Fatalf("before the poll: %q, %v", again.Proxy.SSHCA, err)
	}
	r.sshIdentitiesTaken.Store("sbx_1", false)
	if doc, err = r.decideRuntimeConfig("sbx_1", nil); err != nil || doc.Proxy.SSHCA != "" || doc.Proxy.SSHClientCert != "" || doc.Proxy.SSHClientKey != "" {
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
	if err := proxyagent.UpsertSandboxSentinels(r.root, r.projectID, r.poolID, "sbx_1", nil, nil, grants, nil, ssh); err != nil {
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
	if err := proxyagent.SetSandboxEgress(r.root, r.projectID, r.poolID, "sbx_1", egress.Policy{Passthrough: []string{"pass.example"}}); err != nil {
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
