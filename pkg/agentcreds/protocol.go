// Package agentcreds is the agent credentials protocol: the portable
// list/request contract an agent inside a sandbox uses to ask a human for a
// credential it was not provisioned with, and to learn when it has it.
//
// The package knows nothing about Discobox. It carries the wire types, a
// client, and an http.Handler over a Service interface, so the same in-sandbox
// CLI works against Discobox's sandbox-agent and against any other
// implementation of Service.
//
// A granted credential is delivered by the implementation, not through the
// protocol: Discobox puts a sentinel in the variable the request named, which
// its egress proxy exchanges for the real value on the hosts the grant covers
// (ADR 26-10-27-880), or, for a grant made raw, the value itself or a file
// holding it (ADR 26-10-27-840, 26-12-09-907). Nothing here ever carries a value.
//
// See docs/agent-credentials-protocol.md and
// docs/adr/0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md.
package agentcreds

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// Version is the protocol version every route is served under.
const Version = "v1"

// Client configuration. A client needs a base URL and, for implementations
// that want one, a bearer token. These names and the default address live here
// rather than with any one implementation, so a client built from this package
// alone knows how to find a server.
const (
	// DefaultAddress is the loopback address an implementation is expected to
	// serve on when it serves the protocol locally. Loopback because a server
	// that answers for whoever connects must not be reachable from a sibling
	// machine.
	DefaultAddress = "127.0.0.1:17010"
	// DefaultBaseURL is where a client looks when nothing configures it.
	DefaultBaseURL = "http://" + DefaultAddress
	// URLEnv overrides DefaultBaseURL.
	URLEnv = "DISCOBOX_CREDENTIALS_URL"
	// TokenEnv supplies a bearer token, for implementations that require one.
	TokenEnv = "DISCOBOX_CREDENTIALS_TOKEN" //nolint:gosec // Variable name, not a credential.
)

// Error codes. They are the machine-readable half of a failure, for callers
// that must decide what to do next rather than print a sentence — an agent,
// most of all.
//
// The set is deliberately coarse. It says what the caller should do, never why
// the server said no: unknown, revoked, and expired all report CodeDenied,
// because distinguishing them would tell an untrusted caller more about the
// state of an approval than it needs to know, and the remedy is the same for
// all three.
const (
	// CodeInvalid: the request was malformed. Fix it and retry.
	CodeInvalid = "invalid"
	// CodeDenied: the caller may not do this. Ask for it with `request`.
	CodeDenied = "denied"
	// CodeNotFound: the id means nothing to this server.
	CodeNotFound = "not_found"
	// CodeUnavailable: the server could not answer right now. Retry later; the
	// same call may well succeed.
	CodeUnavailable = "unavailable"
)

// Route paths, relative to the configured base URL. They are named here rather
// than spelled at each call site so client and handler cannot drift.
const (
	// PathCredentials lists granted credentials.
	PathCredentials = "/" + Version + "/credentials"
	// PathRequests creates a credential request; a request ID appended to it
	// reads that request's status.
	PathRequests = "/" + Version + "/credentials/requests"
	// PathEnvironment reads the variables credentials are delivered in now.
	PathEnvironment = "/" + Version + "/credentials/environment"
)

// Request status values. A request settles from Pending to exactly one of
// Granted or Denied and never moves again, by way of Delivering when what a
// person granted is not yet usable where the caller runs.
const (
	StatusPending = "pending"
	// StatusDelivering is granted by a person and not yet usable: the
	// implementation is still delivering it (ADR 26-12-04-514). It is not
	// settled, so a client waiting for an answer keeps waiting through it.
	StatusDelivering = "delivering"
	StatusGranted    = "granted"
	StatusDenied     = "denied"
)

// DeliveryPending is Credential.Delivery for a credential granted and not
// yet usable where the caller runs; empty is delivered.
const DeliveryPending = "pending"

// DefaultDeliveryTimeout is how long a waiting client waits, once a request
// is granted, for what was granted to be delivered (ADR 26-12-04-514 §4). A
// delivery normally takes seconds; one that has not finished in this long is
// stuck rather than slow, and the caller is better told so while it is still
// at the task.
const DefaultDeliveryTimeout = 2 * time.Minute

// Credential is one credential the caller may use, as reported by list. It
// never carries a value: EnvVar is the variable its sentinel is delivered in,
// and Hosts are where it may be sent (ADR 26-10-02-393). Purpose is
// PurposeDelegate for one the caller may give the sandboxes it creates, which
// it is not delivered itself.
//
// Raw is set for one the caller holds the value of rather than a placeholder
// for (RawEnv, RawFile). FileVar is, for one delivered RawEnv, the variable
// the environment read names its file in (RawFileVar's), and empty when that
// read names none because a credential is delivered there; the server that
// answers the environment read decides it, so the two cannot disagree.
//
// Grants are, for one delivered in a variable, each grant it is held to (ADR
// 26-11-03-329 §6): the binding that delivers it, then each addition
// stacking on it, each with its own hosts and expiry. A request is sent when
// some grant allows it, so an addition's hosts go when it lapses while the
// others' stay. Hosts and ExpiresAt are their union and the latest of them.
//
// Rejections are the hosts known to be refusing the credential's value, where
// renewing it did not help: holding a credential is not the same as it
// working, and a 401 a program swallowed is otherwise found out the slow way.
// Empty when nothing is known to refuse it, or the service does not say.
//
// Delivery is DeliveryPending for one granted and not yet usable where the
// caller runs (ADR 26-12-04-514), and Awaiting then says what it waits on;
// both are empty once it is delivered, or when the service does not say.
//
// RouteLists are, for a delegation, the lists what is handed on under it is
// held to, read as CredentialGrant.RouteLists; a credential delivered in a
// variable has them on each of its grants.
type Credential struct {
	SSHIdentity bool                  `json:"sshIdentity,omitempty"`
	Name        string                `json:"name"`
	EnvVar      string                `json:"envVar,omitempty"`
	Hosts       []string              `json:"hosts,omitempty"`
	Purpose     string                `json:"purpose,omitempty"`
	Raw         string                `json:"raw,omitempty"`
	FileVar     string                `json:"fileVar,omitempty"`
	ExpiresAt   *time.Time            `json:"expiresAt,omitempty"`
	Grants      []CredentialGrant     `json:"grants,omitempty"`
	Rejections  []CredentialRejection `json:"rejections,omitempty"`
	Delivery    string                `json:"delivery,omitempty"`
	Awaiting    string                `json:"awaiting,omitempty"`
	RouteLists  []RouteList           `json:"routeLists,omitempty"`
}

// Undelivered marks the credential granted and not yet usable where the
// caller runs, waiting on what awaiting says.
func (c *Credential) Undelivered(awaiting string) {
	c.Delivery, c.Awaiting = DeliveryPending, awaiting
}

// CredentialRejection is one host refusing a credential's value. Reason says
// why trying again will not help (RejectionUnrefreshable and its siblings; an
// implementation may name another), and the times when the host first and most
// recently refused it.
type CredentialRejection struct {
	Host            string    `json:"host"`
	Reason          string    `json:"reason"`
	FirstRejectedAt time.Time `json:"firstRejectedAt"`
	LastRejectedAt  time.Time `json:"lastRejectedAt"`
}

// Why a credential's rejection needs a person rather than another attempt.
const (
	// RejectionUnrefreshable is a value with nothing to renew it by: what was
	// stored is what was refused.
	RejectionUnrefreshable = "unrefreshable"
	// RejectionRefreshFailed is a renewal that was itself refused.
	RejectionRefreshFailed = "refresh-failed"
	// RejectionRejectedAfterRefresh is a renewed value refused too.
	RejectionRejectedAfterRefresh = "rejected-after-refresh"
)

// CredentialGrant is one grant a credential is held to: where it may be sent
// under it, and until when. Adds is an addition (ADR 26-11-03-329 §1).
//
// RouteLists are every list a request sent under the grant is held to, only
// when a list asked for them (ListQuery.Routes): a request must match a route
// in each. None is "not reported", never "no routes": the service predates
// the question, or had more routes than one answer carries.
type CredentialGrant struct {
	Hosts      []string    `json:"hosts"`
	Adds       bool        `json:"adds,omitempty"`
	ExpiresAt  *time.Time  `json:"expiresAt,omitempty"`
	RouteLists []RouteList `json:"routeLists,omitempty"`
}

// RouteList is one of the route lists a credential is held to. Source says
// whose it is (RouteSourceSecret and its siblings; an implementation may name
// another). Routes are in the typed form RequestBody.Routes takes. A list
// with none allows nothing.
type RouteList struct {
	Source string   `json:"source"`
	Routes []string `json:"routes"`
}

// Whose a RouteList is.
const (
	// RouteSourceSecret is the credential's own list, whoever holds it.
	RouteSourceSecret = "secret"
	// RouteSourceConstraint is a further limit the credential itself keeps.
	RouteSourceConstraint = "secret-constraint"
	// RouteSourceBinding is what the caller was granted.
	RouteSourceBinding = "binding"
	// RouteSourceParent is the delegation the grant was handed on under.
	RouteSourceParent = "parent"
)

// ListQuery is what a list asks for beyond the credentials themselves.
type ListQuery struct {
	// Routes asks for the route lists each grant and delegation is held to.
	// They can be many times the size of the rest, so they are only answered
	// when asked for.
	Routes bool
}

// values is the query string a client sends for q.
func (q ListQuery) values() url.Values {
	values := url.Values{}
	if q.Routes {
		values.Set("routes", "true")
	}
	return values
}

// parseListQuery reads a query string into a ListQuery.
func parseListQuery(values url.Values) (ListQuery, error) {
	var query ListQuery
	if raw := values.Get("routes"); raw != "" {
		routes, err := strconv.ParseBool(raw)
		if err != nil {
			return ListQuery{}, fmt.Errorf("%w: routes %q is not true or false", ErrInvalid, raw)
		}
		query.Routes = routes
	}
	return query, nil
}

// ListResponse is the list operation's body.
type ListResponse struct {
	Credentials []Credential `json:"credentials"`
}

// MaxGrantTTLSeconds is the longest lifetime an agent may ask for: thirty days.
//
// An ask is bounded because of what it is for. It is shown to a human as the
// answer already chosen, so it has to be an answer — one an approval can offer
// as a row and a person can read as a span of time. Without a ceiling "forever"
// arrives under another name: a ten-year ask is one Enter away from a
// credential that outlives the project, and a number large enough to overflow a
// duration lands back near zero, which is the one answer that never comes back
// to be asked again.
const MaxGrantTTLSeconds = 30 * 24 * 60 * 60

// DefaultGrantTTL is what an approval lasts when nobody said otherwise: the
// approver named no lifetime, and the agent asked for nothing in particular.
// The server answers an approval that names none with it, the window opens on
// it, and the CLI says it, so the same act mints the same grant wherever it is
// made.
//
// An hour: the shortest answer still long enough to finish the task the
// credential was asked for, and the one that costs nothing to be wrong about —
// a grant that outlives its task is a credential nobody remembers handing out.
const DefaultGrantTTL = time.Hour

// AskedGrantTTL is the lifetime an agent asked for, as RequestBody carries it.
// Zero is "asked for nothing in particular", which is what an ask outside what
// an agent may ask for (MaxGrantTTLSeconds) also becomes.
//
// Out of range is treated as no ask rather than clamped into one. The number
// arrives from inside a sandbox, and the value of an ask is that a person is
// shown what the agent said it needed; a number nobody could have meant is not
// that, and quietly rewriting it to thirty days would put words in the agent's
// mouth. The range check is also what keeps the multiplication below from
// overflowing, which would land a huge ask back near zero — indistinguishable
// from forever once rounded to whole seconds.
func AskedGrantTTL(seconds int64) time.Duration {
	if seconds <= 0 || seconds > MaxGrantTTLSeconds {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// What a binding lets the caller do with a credential, as list reports it:
// use it, or give it to the sandboxes it creates. A request asks for either or
// both, as its use and delegate parts (ADR 26-11-02-022 §1).
const (
	// PurposeUse is a credential delivered in its variable.
	PurposeUse = "use"
	// PurposeDelegate is a credential the caller may give the sandboxes it
	// creates. It authorizes nothing the caller sends itself.
	PurposeDelegate = "delegate"
)

// How a credential is delivered when the caller holds its value rather than
// a placeholder for it, as list and a granted request report it. Only a
// person delivers one so; a request never asks for it. Empty is a placeholder.
const (
	// RawEnv puts the value in the variable.
	RawEnv = "env"
	// RawFile puts the path of a file holding the value in the variable.
	RawFile = "file"
)

// RawFileVar is the variable the environment read names the file of a value
// delivered RawEnv in, for a process started before it arrived: a harness's
// tool calls inherit the harness's launch environment, so the value in envVar
// never reaches them, but its file does (ADR 26-12-01-794). It is only the
// name: the environment read leaves it out when a credential is delivered in
// a variable of that name, which keeps it.
func RawFileVar(envVar string) string {
	return envVar + "_FILE"
}

// RequestBody asks a human for a credential: to use it, to delegate it, or
// both, in one request a person answers at once (ADR 26-11-02-022 §1).
//
// GrantTTLSeconds is how long the agent asks the approval to last, for both
// parts. It is a suggestion, not a term: the approver sees it as the answer
// already chosen and may pick any other. Zero asks for nothing in particular,
// and the ceiling is MaxGrantTTLSeconds, so forever is not something an agent
// can ask for — the human may still grant it, but the one answer that never
// comes back to be asked again is never the default.
//
// The use part is EnvVar with Hosts, Routes or Policies: where the
// credential will be sent, delivered in the variable. Delegate is the
// delegate part, which names no variable. A request has at least one part.
//
// Hosts and Routes name destinations. A host is shorthand for one route to
// that exact host and no host beneath it (ADR 26-10-02-393). A route is the
// typed form `[METHODS ]HOSTS[PATHS][ graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][ ssh=auth[:PORTS]][ git=fetch,push]`
// (ADR 26-10-27-880 §4), such as `GET api.github.com/repos/o/r/**` or
// `api.github.com/graphql graphql=query`; the protocol carries it as written
// and the implementation reads it. Policies name credential policy files
// instead (ADR 26-10-30-584); on one part they are exclusive with routes and
// hosts.
//
// Add asks for the use part's routes in addition to what the caller holds
// (ADR 26-11-03-329 §4): granted so, they are an addition beside the binding
// delivering EnvVar, with a lifetime of their own, and that binding is left
// as it is. Without it the use part is the caller's whole use of the
// credential, replacing what it holds. The approver may grant either way.
//
// Justification is shown to the person answering; nothing evaluates it.
type RequestBody struct {
	SSHIdentity     bool          `json:"sshIdentity,omitempty"`
	Name            string        `json:"name"`
	EnvVar          string        `json:"envVar,omitempty"`
	Add             bool          `json:"add,omitempty"`
	Hosts           []string      `json:"hosts,omitempty"`
	Routes          []string      `json:"routes,omitempty"`
	Policies        []Policy      `json:"policies,omitempty"`
	Delegate        *DelegatePart `json:"delegate,omitempty"`
	Justification   string        `json:"justification,omitempty"`
	GrantTTLSeconds int64         `json:"grantTTLSeconds,omitempty"`
}

// Uses reports whether the request has a use part.
func (b RequestBody) Uses() bool {
	return b.SSHIdentity || b.EnvVar != "" || len(b.Hosts) > 0 || len(b.Routes) > 0 || len(b.Policies) > 0
}

// DelegatePart is the part of a request that asks to give the credential to
// the sandboxes the caller creates. Routes or Policies, never both.
type DelegatePart struct {
	Routes   []string `json:"routes,omitempty"`
	Policies []Policy `json:"policies,omitempty"`
}

// Policy names one credential policy file in a request (ADR 26-11-02-022 §2).
// File is how the caller named it, and what an approver is shown; Args are
// its arguments. Document is the file's JSON object, carried as it was read:
// the implementation validates and resolves it, never the client, which reads
// the file and fills Document in before sending.
type Policy struct {
	File     string            `json:"file"`
	Args     map[string]string `json:"args,omitempty"`
	Document json.RawMessage   `json:"document,omitempty"`
}

// Limits on what a request may carry (ADR 26-11-02-022 §2). A client refuses
// a document over MaxPolicyBytes naming its file; the implementation refuses
// a request over any of them.
const (
	// MaxPolicyBytes bounds one policy document.
	MaxPolicyBytes = 64 << 10
	// MaxPartRoutes bounds the routes one part resolves to.
	MaxPartRoutes = 512
	// MaxRequestRouteBytes bounds what a whole request resolves to: the JSON
	// encoding of every route it stores, each part's and each policy's. A
	// count of routes does not bound their size: a small document can
	// expand its arguments into a route of a megabyte, so a request's limit
	// is on what it resolves to, not only on what it sent.
	MaxRequestRouteBytes = 256 << 10
)

// RequestStatus is what request and its poll both answer with. Status is
// pending until a person answers; then granted when any part was, denied
// when none was, and delivering while a granted part is still delivering
// (ADR 26-12-04-514). Use and Delegate report each part the request has (ADR
// 26-11-02-022 §4). Message is, on a denial, what whoever denied it said:
// why, and what to do instead (ADR 26-12-04-993).
type RequestStatus struct {
	RequestID string      `json:"requestId"`
	Status    string      `json:"status"`
	Message   string      `json:"message,omitempty"`
	Use       *PartStatus `json:"use,omitempty"`
	Delegate  *PartStatus `json:"delegate,omitempty"`
}

// PartStatus is one part of a request. Once granted, Credential is what the
// caller now holds under it, as the approver chose it: the hosts and lifetime
// may differ from the ones asked for. A credential granted for use is in its
// variable for every command started from then on. While the part is
// delivering, Credential is what it will hold, and its Awaiting says what
// delivery waits on.
//
// GrantedAs is, once the use part is granted, how (ADR 26-11-03-329 §4):
// GrantedAsAdd, beside what the caller held in the variable, which stays as
// it was; GrantedAsReplace, its whole use of the credential, in place of what
// it held. It may differ from what was asked.
type PartStatus struct {
	Status     string      `json:"status"`
	Credential *Credential `json:"credential,omitempty"`
	GrantedAs  string      `json:"grantedAs,omitempty"`
}

// How a granted use part was granted.
const (
	GrantedAsAdd     = "add"
	GrantedAsReplace = "replace"
)

// Settled reports whether a request has reached a terminal status, which is
// what a polling client waits for. Delivering is not one.
func (s RequestStatus) Settled() bool {
	return s.Status == StatusGranted || s.Status == StatusDenied
}

// Undelivered marks a granted part as delivering, awaiting what awaiting
// says, and the request with it. A part that is not granted is left as it
// is: delivery only ever holds a grant back, never makes one.
func (s *RequestStatus) Undelivered(part *PartStatus, awaiting string) {
	if part == nil || part.Status != StatusGranted {
		return
	}
	part.Status = StatusDelivering
	if part.Credential != nil {
		part.Credential.Undelivered(awaiting)
	}
	if s.Status == StatusGranted {
		s.Status = StatusDelivering
	}
}

// Complete reports whether every part the request has was granted: what a
// waiting client exits zero on, since a shell-driven agent reads zero as
// having what it asked for.
func (s RequestStatus) Complete() bool {
	if s.Status != StatusGranted {
		return false
	}
	for _, part := range []*PartStatus{s.Use, s.Delegate} {
		if part != nil && part.Status != StatusGranted {
			return false
		}
	}
	return true
}

// EnvironmentResponse is what the environment read answers with: every
// variable a credential is delivered in, and what is delivered there now, and
// RawFileVar's variable for each value handed over in its variable, for
// a process that started before a grant to take it up — a harness's tool
// shell inherits the harness's launch environment, never a later one. In
// Discobox each value is the credential's sentinel, a placeholder only this
// sandbox's egress exchanges, never the credential itself, or, for one
// handed over raw, the path of the file holding it: in its variable
// for RawFile, in RawFileVar's for RawEnv.
type EnvironmentResponse struct {
	Variables map[string]string `json:"variables"`
}

// ErrorResponse is the body of every non-2xx response. Code is one of the
// Code* constants; Error is the human sentence behind it.
type ErrorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}
