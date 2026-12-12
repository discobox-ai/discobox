package sandboxruntime

import (
	"strings"
	"testing"
)

// The pool's SSH CA reaches only an agent that says it takes the SSH part of
// the document, as its identities do: an older agent's decoder refuses a
// field it does not know (ADR 26-12-02-744). Until the poll says, the
// record's own answer stands.
func TestSSHCAIsSentOnlyToAnAgentThatTakesIt(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	doc, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Proxy == nil || doc.Proxy.SSHCA != "" {
		t.Fatalf("sent an SSH CA before the agent said it takes one: %+v", doc.Proxy)
	}
	r.sshIdentitiesTaken.Store("sbx_1", true)
	if doc, err = r.decideRuntimeConfig("sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc.Proxy.SSHCA, "ssh-ed25519 ") {
		t.Fatalf("SSH CA = %q, want the pool's Ed25519 key", doc.Proxy.SSHCA)
	}
	// A restarted pool agent has not polled yet: the recorded document,
	// which named the CA, decides.
	r.sshIdentitiesTaken.Delete("sbx_1")
	if again, err := r.decideRuntimeConfig("sbx_1", nil); err != nil || again.Proxy.SSHCA != doc.Proxy.SSHCA {
		t.Fatalf("before the poll: %q, %v", again.Proxy.SSHCA, err)
	}
	r.sshIdentitiesTaken.Store("sbx_1", false)
	if doc, err = r.decideRuntimeConfig("sbx_1", nil); err != nil || doc.Proxy.SSHCA != "" {
		t.Fatalf("kept sending the CA to an agent that does not take it: %q, %v", doc.Proxy.SSHCA, err)
	}
}
