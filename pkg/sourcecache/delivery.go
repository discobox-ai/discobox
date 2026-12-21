package sourcecache

import "strings"

// Delivery records how far one source has reached its pool. Credentials never
// belong in this record; only the URL fields needed by git credential fill do.
//
// Bindings marks a bound source (ADR 26-12-21-520 §4): the one git route
// binding the pool pulled it with, or, with status BindingConflict, every
// binding that qualified when more than one did. A bound source that did not
// deliver is final for a client's credential: no client lends one for it, and
// none fetches it with its own Git configuration.
type Delivery struct {
	Status   string    `json:"status"`
	Protocol string    `json:"protocol,omitempty"`
	Host     string    `json:"host,omitempty"`
	Path     string    `json:"path,omitempty"`
	Bindings []Binding `json:"bindings,omitempty"`
}

// Bound reports whether the pool pulled the source with a git route binding,
// or found more than one: either way no client lends a credential for it.
func (d Delivery) Bound() bool {
	return len(d.Bindings) > 0
}

const (
	Delivered       = "delivered"
	NeedsCredential = "needs_credential" //nolint:gosec // A delivery status, never a credential.
	MissingCommit   = "missing_commit"
	Unreachable     = "unreachable"
	// BindingConflict is a source the pool did not pull because more than
	// one of the box's bindings is a git route binding for its remote (ADR
	// 26-12-21-520 §3). A person removes or narrows one of Bindings.
	BindingConflict = "binding_conflict"
)

// BoundFailure says why a bound source did not deliver, naming its bindings
// and the remote's answer, so a person fixes the binding rather than the
// client. It is empty for a source that is not bound, or that delivered.
func (d Delivery) BoundFailure() string {
	if !d.Bound() || d.Status == Delivered || d.Status == Refreshed {
		return ""
	}
	remote := strings.Trim(d.Host+"/"+d.Path, "/")
	if remote == "" {
		remote = "the source's remote"
	}
	names := make([]string, 0, len(d.Bindings))
	for _, b := range d.Bindings {
		names = append(names, b.String())
	}
	if d.Status == BindingConflict {
		return "the pool did not fetch " + remote + " because more than one of the discobox's secret bindings has a git=fetch route for it (" + strings.Join(names, ", ") + "); remove or narrow all but one"
	}
	var answer string
	switch d.Status {
	case NeedsCredential:
		answer = "the remote did not accept its credential"
	case MissingCommit:
		answer = "the remote does not have the commit the discobox was created from"
	case MissingBranch:
		answer = "the remote does not have the branch"
	case Unreachable:
		answer = "the remote could not be reached"
	default:
		answer = "the fetch ended " + d.Status
	}
	return "the pool fetched " + remote + " with the discobox's secret binding " + strings.Join(names, ", ") + ", and " + answer + "; fix the binding, since a credential from this machine is not used for a source a binding covers"
}

// String names the binding as a person reads it: its ID and its variables.
func (b Binding) String() string {
	switch {
	case b.ID == "" && len(b.Env) == 0:
		return "(unnamed)"
	case len(b.Env) == 0:
		return b.ID
	case b.ID == "":
		return strings.Join(b.Env, ", ")
	}
	return b.ID + " (" + strings.Join(b.Env, ", ") + ")"
}

// Binding names one of a box's secret bindings: its ID, and the variables
// its credential is delivered in, when the pool knows them.
type Binding struct {
	ID  string   `json:"id"`
	Env []string `json:"env,omitempty"`
}

// Credential is lent for a single pull request and is never persisted. In
// the pool agent's own bound pull it is the box's sentinel instead (ADR
// 26-12-21-520 §2), which the pool's proxy swaps for the binding's value.
type Credential struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// PullRequest is the control plane's immutable source description for one pull.
// Only Credential comes from the client; the source is read from the sandbox.
type PullRequest struct {
	WorkingPath string      `json:"workingPath,omitempty"`
	Key         string      `json:"key"`
	Remote      string      `json:"remote"`
	SandboxID   string      `json:"sandboxId"`
	Slug        string      `json:"slug"`
	Commit      string      `json:"commit"`
	Branch      string      `json:"branch"`
	Snapshot    bool        `json:"snapshot"`
	Credential  *Credential `json:"credential,omitempty"`
}

// A refresh's own outcomes (ADR 26-11-24-142 §4). NeedsCredential and
// Unreachable mean for a refresh what they mean for a delivery.
const (
	// Refreshed is a refresh that reached the remote and wrote what it has.
	Refreshed = "refreshed"
	// MissingBranch is a refresh of one branch the remote does not have.
	MissingBranch = "missing_branch"
)

// RefreshRequest is the control plane's description of one refresh of a
// delivered source's namespace from its remote (ADR 26-11-24-142 §1). As
// with a pull, only Credential comes from the client.
type RefreshRequest struct {
	Key       string `json:"key"`
	Remote    string `json:"remote"`
	SandboxID string `json:"sandboxId"`
	Slug      string `json:"slug"`
	// Branch narrows the refresh to the remote's one branch, and its tags.
	// Empty refreshes every branch and tag, and drops the namespace's
	// branches the remote no longer has.
	Branch     string      `json:"branch,omitempty"`
	Credential *Credential `json:"credential,omitempty"`
}

// RefUpdate is one ref a refresh moved in a namespace, by its name there
// (refs/remotes/origin/<branch>, refs/tags/<tag>). Old is empty for a ref the
// refresh created, New for one it deleted.
type RefUpdate struct {
	Ref string `json:"ref"`
	Old string `json:"old,omitempty"`
	New string `json:"new,omitempty"`
}

// Refresh is a refresh's outcome: Status is Refreshed, NeedsCredential (with
// the credential target), Unreachable or MissingBranch, and Updates the refs
// a Refreshed one moved, none when it was already current.
type Refresh struct {
	Delivery
	Updates []RefUpdate `json:"updates,omitempty"`
}
