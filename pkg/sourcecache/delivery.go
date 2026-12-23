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
//
// Answer is set only on a bound source that did not deliver, when the remote
// or the pool's proxy said more than the status does: AnswerNotFound,
// AnswerForbidden or AnswerBlocked. BoundFailure words its advice from it, so
// a person is sent to the binding only when the binding is the likely cause.
type Delivery struct {
	Status   string    `json:"status"`
	Protocol string    `json:"protocol,omitempty"`
	Host     string    `json:"host,omitempty"`
	Path     string    `json:"path,omitempty"`
	Bindings []Binding `json:"bindings,omitempty"`
	Answer   string    `json:"answer,omitempty"`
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

// A bound pull's Answer: what the remote, or the pool's proxy, said to a
// fetch that failed for a reason the status does not name.
const (
	// AnswerNotFound is an HTTP 404 from the remote: the repository does not
	// exist, or the binding's credential cannot see it.
	AnswerNotFound = "not_found"
	// AnswerForbidden is an HTTP 403 from the remote with no authentication
	// challenge: the credential was read and refused access.
	AnswerForbidden = "forbidden"
	// AnswerBlocked is a refusal by the pool's proxy, which never sent the
	// request on: the box's egress rules or the binding's routes stopped it.
	AnswerBlocked = "blocked"
)

// BoundFailure says why a bound source did not deliver: it names the bindings,
// the remote's answer, and what to check, which is the binding only when the
// answer points at it. It is empty for a source that is not bound, that
// delivered or refreshed, or whose refresh found no such branch: the binding
// worked, and the ordinary missing-branch error names the branch.
func (d Delivery) BoundFailure() string {
	if !d.Bound() || d.Status == Delivered || d.Status == Refreshed || d.Status == MissingBranch {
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
	var answer, advice string
	switch {
	case d.Answer == AnswerBlocked:
		answer = "the pool's proxy blocked the fetch"
		advice = "check the discobox's egress rules and the binding's routes"
	case d.Answer == AnswerNotFound:
		answer = "the remote answered that the repository does not exist, or that the binding's credential cannot see it (HTTP 404)"
		advice = "check the source's address and the credential's access to the repository"
	case d.Answer == AnswerForbidden:
		answer = "the remote refused the binding's credential access to the repository (HTTP 403)"
		advice = "fix the binding, or the credential's access to the repository"
	case d.Status == NeedsCredential:
		answer = "the remote did not accept its credential"
		advice = "fix the binding"
	case d.Status == MissingCommit:
		answer = "the remote does not have the commit the discobox was created from"
		advice = "push that commit to the remote, or create the discobox from a commit the remote has"
	case d.Status == Unreachable:
		answer = "the remote could not be reached"
		advice = "check the source's address and the pool's network; the binding may not be the cause"
	default:
		answer = "the fetch ended " + d.Status
		advice = "check the binding"
	}
	return "the pool fetched " + remote + " with the discobox's secret binding " + strings.Join(names, ", ") + ", and " + answer + "; " + advice + ". A credential from this machine is not used for a source a binding covers"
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
