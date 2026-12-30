// Package execcaller is who caused an operation on an exec in a box: what the
// server signs into a sandbox agent's token, what the agent records beside
// the exec and its events, and how a listing's caller filter matches it
// (ADR 26-12-21-903).
//
// It is shared because the server signs a caller and filters a stopped box's
// inventory, the sandbox agent records callers and filters a running box's
// listings, and the CLI writes them out. All three must agree on what a
// caller is and on what a filter selects.
package execcaller

import (
	"errors"
	"fmt"
	"strings"
)

// Claim is the token claim that carries a Caller, as a JSON object.
const Claim = "caller"

// The kinds of caller. A reader keeps a kind it does not know as it is: a
// newer server may name one that this build does not.
const (
	// KindUser is the operator. In a record an earlier release made it may
	// also be a user of Discobot, a front end that was removed.
	KindUser = "user"
	// KindPerson is someone a people issuer's token names.
	KindPerson = "person"
	// KindWorkload is an OIDC workload.
	KindWorkload = "workload"
	// KindSandbox is another box. It is recorded as itself, with the user
	// whose authority it carries beside it.
	KindSandbox = "sandbox"
	// KindServer is the server on its own account. It has no ID.
	KindServer = "server"
	// KindAgent is the box's sandbox agent on its own account. It has no ID,
	// and no token ever names it.
	KindAgent = "agent"
)

// Unknown is the filter that selects what has no recorded caller, and the
// word a listing shows for one.
const Unknown = "unknown"

// The prefixes of a Credential, which say what the ID after them is of.
const (
	peerPrefix   = "peer:"
	sshKeyPrefix = "ssh-key:"
)

// Caller is who caused an operation. The zero Caller is one nobody recorded,
// which reads as Unknown and never as the agent or the default user.
//
// Every field is an identifier that authorizes nothing. None is a name, a
// login or an email: what is stored in a box is readable by whatever runs
// there, and a reader looks names up by these IDs (ADR 26-12-21-903 §3).
type Caller struct {
	Kind string `json:"kind"`
	// ID is the principal's stable ID. The server and the agent have none.
	ID string `json:"id,omitempty"`
	// User is, for a box, the ID of the user whose authority it carries.
	User string `json:"user,omitempty"`
	// Credential is the ID of what authenticated the caller, when ID does not
	// say: PeerCredential or SSHKeyCredential.
	Credential string `json:"credential,omitempty"`
	// Reason is what the operation was for, in the server's or the agent's
	// words and never the caller's.
	Reason string `json:"reason,omitempty"`
}

// Agent is the box's sandbox agent acting on its own account, for reason.
func Agent(reason string) Caller { return Caller{Kind: KindAgent, Reason: reason} }

// Server is the server acting on its own account, for reason.
func Server(reason string) Caller { return Caller{Kind: KindServer, Reason: reason} }

// PeerCredential names the enrolled peer a caller was authenticated by.
func PeerCredential(peerID string) string { return peerPrefix + peerID }

// SSHKeyCredential names the SSH key a caller was authenticated by: a project
// key's ID, or the fingerprint of a line of the server's authorized_keys.
func SSHKeyCredential(key string) string { return sshKeyPrefix + key }

// PeerID is the ID of the enrolled peer credential names, if it names one.
func PeerID(credential string) (string, bool) { return strings.CutPrefix(credential, peerPrefix) }

// SSHKey is the ID or fingerprint of the SSH key credential names, if it
// names one.
func SSHKey(credential string) (string, bool) { return strings.CutPrefix(credential, sshKeyPrefix) }

// Known reports whether a caller was recorded at all.
func (c Caller) Known() bool { return c.Kind != "" }

// ValidateClaim refuses a caller a token may not carry. The signature says
// who wrote it, so this is for a claim that says nothing or says something no
// server signs: the agent's own kind, which only the agent may record.
func (c Caller) ValidateClaim() error {
	switch c.Kind {
	case "":
		return errors.New("the caller claim names no kind")
	case KindAgent, Unknown:
		return fmt.Errorf("the caller claim names the kind %q, which no token may", c.Kind)
	}
	return nil
}

// Matches reports whether a listing filtered by filter shows what c caused:
// filter is c's kind, ID or credential, or Unknown for a caller nobody
// recorded. User never matches: asking for the operator would otherwise
// return every box's execs as well (ADR 26-12-21-903 §5).
//
// The sandbox agent's event store applies the same rule as a query. A test
// there holds the two together.
func (c Caller) Matches(filter string) bool {
	if !c.Known() {
		return filter == Unknown
	}
	return filter != "" && (filter == c.Kind || filter == c.ID || filter == c.Credential)
}
