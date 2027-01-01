package proxyagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/pool-agent/pooltelemetry"
	"github.com/discobox-ai/discobox/proxy"
)

// The pool half of the agent credentials protocol (ADR 0031): it relays a
// sandbox's list and requests to the control plane, and answers its host
// trusts and egress audit from this process (ADR 0149, ADR 26-10-02-678). It
// hands out no values: a credential granted to the sandbox is delivered as an
// injected sentinel like any other (ADR 26-10-27-880).
//
// The sandbox reaches it over the same mTLS material the egress bridge already
// uses, so the client certificate — issued per sandbox, CN = sandbox ID — is
// the identity. The sandbox holds no control-plane credential and takes part in
// no authorization decision.

// credentialBrokerTimeout bounds one control-plane call made on a sandbox's
// behalf. It is shorter than a human's patience and longer than any healthy
// round trip; a hung control plane must fail the agent's call, not hold its
// process open.
const credentialBrokerTimeout = 15 * time.Second

// errControlPlaneUnreachable marks a control-plane call that got no answer
// from the control plane: no request was sent, or no response or no whole
// body came back. Every such error the client returns wraps it beside its
// cause, so the pool's own callers log the cause, and the broker can tell it
// from an answer the control plane gave (forSandbox).
var errControlPlaneUnreachable = errors.New("the control plane is not reachable from the pool right now")

// controlPlaneCredentials calls the control plane's agent credentials broker
// routes with the scoped token from ResolveContextFile — the same file the
// sentinel resolver reads, re-read per call so a token refresh takes effect
// without restarting the unit.
type controlPlaneCredentials struct {
	contextPath string
	client      *http.Client
}

// credentialDoc is one credential the control plane says a sandbox holds.
// Purpose is read when the control plane says it: a delegate grant, which is
// nothing the sandbox is delivered.
type credentialDoc struct {
	SSHIdentity bool     `json:"sshIdentity,omitempty"`
	Name        string   `json:"name"`
	EnvVar      string   `json:"envVar"`
	Hosts       []string `json:"hosts,omitempty"`
	SecretID    string   `json:"secretId"`
	GrantID     string   `json:"grantId"`
	Purpose     string   `json:"purpose,omitempty"`
	// Raw is how the sandbox holds the value itself, when it does rather
	// than a sentinel (ADR 26-10-27-840).
	Raw       string     `json:"raw,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	// Grants are, for a use, each grant its sentinel is held to (ADR
	// 26-11-03-329 §3); a control plane from before grants sends none.
	Grants []credentialGrantDoc `json:"grants,omitempty"`
	// Rejections are the hosts refusing the credential's value (#1745); a
	// control plane from before them sends none.
	Rejections []credentialRejectionDoc `json:"rejections,omitempty"`
	// RouteLists are, for a delegate grant, the lists it is held to, when
	// asked for (credentialGrantDoc.RouteLists).
	RouteLists []agentcreds.RouteList `json:"routeLists,omitempty"`
}

// credentialRejectionDoc is one host refusing a credential, as the control
// plane lists it.
type credentialRejectionDoc struct {
	Host        string    `json:"host"`
	Reason      string    `json:"reason"`
	FirstSeenAt time.Time `json:"firstSeenAt"`
	LastSeenAt  time.Time `json:"lastSeenAt"`
}

// credentialGrantDoc is one grant of a credential as the control plane lists
// it. BindingID and BindingRevision mark it as the pool's grants are marked
// (secretroute.Grant.Binding); a control plane from before marks sends no
// revision.
type credentialGrantDoc struct {
	BindingID       string     `json:"bindingId,omitempty"`
	BindingRevision string     `json:"bindingRevision,omitempty"`
	Hosts           []string   `json:"hosts"`
	Adds            bool       `json:"adds,omitempty"`
	ExpiresAt       *time.Time `json:"expiresAt,omitempty"`
	// RouteLists are the lists it is held to, when asked for: the protocol's
	// own type, whose JSON is the control plane's too. A control plane from
	// before them ignores the question and sends none.
	RouteLists []agentcreds.RouteList `json:"routeLists,omitempty"`
}

type listCredentialsDoc struct {
	Credentials []credentialDoc `json:"credentials"`
}

// createCredentialRequestDoc is an ask as the control plane takes it: a use
// part (EnvVar with Hosts, Routes or Policies), a delegate part, or both (ADR
// 26-11-02-022 §1). Policies and the delegate part are the protocol's own
// types, whose JSON is the control plane's too, so each policy document is
// carried as the bytes the sandbox sent and never re-encoded here.
type createCredentialRequestDoc struct {
	SSHIdentity     bool                     `json:"sshIdentity,omitempty"`
	SandboxID       string                   `json:"sandboxId"`
	Name            string                   `json:"name"`
	EnvVar          string                   `json:"envVar,omitempty"`
	Add             bool                     `json:"add,omitempty"`
	Hosts           []string                 `json:"hosts,omitempty"`
	Routes          []string                 `json:"routes,omitempty"`
	Policies        []agentcreds.Policy      `json:"policies,omitempty"`
	Delegate        *agentcreds.DelegatePart `json:"delegate,omitempty"`
	Justification   string                   `json:"justification,omitempty"`
	GrantTTLSeconds int64                    `json:"grantTTLSeconds,omitempty"`
}

// credentialRequestStatusDoc is a request's status as the control plane
// answers it: pending until answered, then granted when any part was, and
// each part the request has.
type credentialRequestStatusDoc struct {
	RequestID string                          `json:"requestId"`
	Status    string                          `json:"status"`
	Message   string                          `json:"message,omitempty"`
	Use       *credentialRequestPartStatusDoc `json:"use,omitempty"`
	Delegate  *credentialRequestPartStatusDoc `json:"delegate,omitempty"`
}

// credentialRequestPartStatusDoc is one part of a request. Name, EnvVar and
// Hosts are what was granted, read when the control plane says them.
type credentialRequestPartStatusDoc struct {
	SSHIdentity bool       `json:"sshIdentity,omitempty"`
	Status      string     `json:"status"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	Name        string     `json:"name,omitempty"`
	EnvVar      string     `json:"envVar,omitempty"`
	Hosts       []string   `json:"hosts,omitempty"`
	// Raw is, once the use part is granted, the delivery of the value itself
	// the approver chose (ADR 26-10-27-840 §2), so the agent is told it holds
	// the value.
	Raw string `json:"raw,omitempty"`
	// GrantedAs is, once the use part is granted, whether as an addition or
	// a replacement (ADR 26-11-03-329 §4).
	GrantedAs string `json:"grantedAs,omitempty"`
	// BindingID and BindingRevision are, once the use part is granted, the
	// grant the proxy must hold before the sandbox is told it is delivered
	// (ADR 26-12-04-514 §2); a control plane from before marks sends none.
	BindingID       string `json:"bindingId,omitempty"`
	BindingRevision string `json:"bindingRevision,omitempty"`
}

func (c *controlPlaneCredentials) list(ctx context.Context, sandboxID string, routes bool) ([]credentialDoc, error) {
	var out listCredentialsDoc
	query := url.Values{"sandboxId": []string{sandboxID}}
	if routes {
		query.Set("routes", "true")
	}
	if err := c.do(ctx, http.MethodGet, "sandbox-credentials", query, nil, &out); err != nil {
		return nil, err
	}
	return out.Credentials, nil
}

func (c *controlPlaneCredentials) createRequest(ctx context.Context, body createCredentialRequestDoc) (credentialRequestStatusDoc, error) {
	var out credentialRequestStatusDoc
	err := c.do(ctx, http.MethodPost, "sandbox-credential-requests", nil, body, &out)
	return out, err
}

func (c *controlPlaneCredentials) requestStatus(ctx context.Context, sandboxID, requestID string) (credentialRequestStatusDoc, error) {
	var out credentialRequestStatusDoc
	query := url.Values{"sandboxId": []string{sandboxID}}
	path := "sandbox-credential-requests/" + url.PathEscape(requestID)
	err := c.do(ctx, http.MethodGet, path, query, nil, &out)
	return out, err
}

func (c *controlPlaneCredentials) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	rc, err := readResolveContext(c.contextPath)
	if err != nil || rc.Token == "" || rc.ControlPlaneURL == "" || rc.PoolID == "" {
		// No usable credential yet is about the pool, not the sandbox: the
		// sandbox is told to try again, the way the resolver holds a request
		// it cannot prove who it is for (ADR 26-11-17-078).
		return errors.New("pool has no control-plane credential yet")
	}
	endpoint := fmt.Sprintf("%s/api/pool-agent/%s/%s", rc.ControlPlaneURL, url.PathEscape(rc.PoolID), path)
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("%w: %w", errControlPlaneUnreachable, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+rc.Token)
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errControlPlaneUnreachable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return controlPlaneError(resp)
	}
	if out == nil {
		return nil
	}
	// Read the body apart from decoding it: a read that breaks off is no
	// answer, but a whole body that does not decode is one the control plane
	// gave, and is reported as such. The control plane sizes the routes it
	// lists by the same limit.
	data, err := io.ReadAll(io.LimitReader(resp.Body, agentcreds.MaxResponseBytes))
	if err != nil {
		return fmt.Errorf("%w: %w", errControlPlaneUnreachable, err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("control plane answered %s %s with a body the pool cannot read: %w", method, path, err)
	}
	return nil
}

// telemetrySettings reads what the pool's own processes export and where.
func (c *controlPlaneCredentials) telemetrySettings(ctx context.Context) (telemetry.PoolSettings, error) {
	var out telemetry.PoolSettings
	err := c.do(ctx, http.MethodGet, pooltelemetry.Route, nil, nil, &out)
	return out, err
}

// controlPlaneError maps a control-plane failure onto the protocol's errors, so
// a refusal reaches the agent as a refusal rather than as a generic 500 from
// two hops away.
func controlPlaneError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	message := strings.TrimSpace(string(data))
	// The control plane answers errors as RFC 7807 problem documents; surface
	// the human-readable half and drop the envelope.
	var problem struct {
		Detail string `json:"detail"`
		Title  string `json:"title"`
	}
	if json.Unmarshal(data, &problem) == nil {
		if detail := strings.TrimSpace(problem.Detail); detail != "" {
			message = detail
		} else if title := strings.TrimSpace(problem.Title); title != "" {
			message = title
		}
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", agentcreds.ErrNotFound, message)
	case http.StatusUnauthorized:
		// About the pool's own assertion, never the sandbox's request: one
		// that expired across a host sleep is replaced within seconds, so the
		// sandbox is told to try again rather than that it was refused
		// (ADR 26-11-17-078 §3).
		return fmt.Errorf("control plane did not take this pool's credential: %s", message)
	case http.StatusForbidden:
		return fmt.Errorf("%w: %s", agentcreds.ErrDenied, message)
	case http.StatusBadRequest, http.StatusConflict:
		return fmt.Errorf("%w: %s", agentcreds.ErrInvalid, message)
	default:
		return fmt.Errorf("control plane returned %d: %s", resp.StatusCode, message)
	}
}

// credentialBroker serves the protocol for one sandbox. A fresh one is built
// per connection from the client certificate, so a sandbox's identity is
// structurally not something it can pass in a request body.
type credentialBroker struct {
	sandboxID   string
	controlPlan *controlPlaneCredentials
	// policy is what the running proxy enforces: SecretsFile as it last
	// took it, which holds each sandbox's sentinels, their grants and its
	// credential environment. A grant is delivered once it is there (ADR
	// 26-12-04-514 §2).
	policy *policyPublisher
	trusts *hostTrusts
	// proxy is the server this process runs, whose audit trail the broker
	// reads this sandbox's rows from.
	proxy *proxy.Server
	// logger records what forSandbox keeps from the sandbox.
	logger *slog.Logger
}

// forSandbox is a control-plane call's error as the sandbox is told it. A call
// that got no answer is told as errControlPlaneUnreachable alone: its cause
// names how this host reaches the control plane (a socket path, a URL, the
// pool's route), which the sandbox can neither act on nor be told, so it is
// logged here instead, unless the sandbox hung up first. The sentence carries
// no protocol code, so it reads as unavailable and a waiting client keeps
// polling through it. An answer the control plane gave passes as it is.
func (b *credentialBroker) forSandbox(ctx context.Context, err error) error {
	if !errors.Is(err, errControlPlaneUnreachable) {
		return err
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		b.logger.Warn("agent credentials: no answer from the control plane", "sandbox", b.sandboxID, "error", err)
	}
	return errControlPlaneUnreachable
}

var _ agentcreds.Service = (*credentialBroker)(nil)

func (b *credentialBroker) List(ctx context.Context, query agentcreds.ListQuery) ([]agentcreds.Credential, error) {
	docs, err := b.controlPlan.list(ctx, b.sandboxID, query.Routes)
	if err != nil {
		return nil, b.forSandbox(ctx, err)
	}
	applied := b.policy.appliedDoc()
	out := make([]agentcreds.Credential, 0, len(docs))
	for _, doc := range docs {
		credential := agentcreds.Credential{
			Name:        doc.Name,
			SSHIdentity: doc.SSHIdentity,
			EnvVar:      doc.EnvVar,
			Hosts:       doc.Hosts,
			Purpose:     doc.Purpose,
			Raw:         doc.Raw,
			ExpiresAt:   doc.ExpiresAt,
			RouteLists:  doc.RouteLists,
		}
		var marks []grantMark
		for _, grant := range doc.Grants {
			credential.Grants = append(credential.Grants, agentcreds.CredentialGrant{Hosts: grant.Hosts, Adds: grant.Adds, ExpiresAt: grant.ExpiresAt, RouteLists: grant.RouteLists})
			if grant.BindingID != "" && grant.BindingRevision != "" {
				marks = append(marks, grantMark{binding: grant.BindingID, revision: grant.BindingRevision})
			}
		}
		if doc.Purpose != agentcreds.PurposeDelegate {
			if awaiting := undelivered(applied, b.sandboxID, doc.EnvVar, doc.Raw, doc.SSHIdentity, marks); awaiting != "" {
				credential.Undelivered(awaiting)
			}
		}
		for _, rejection := range doc.Rejections {
			credential.Rejections = append(credential.Rejections, agentcreds.CredentialRejection{
				Host: rejection.Host, Reason: rejection.Reason, FirstRejectedAt: rejection.FirstSeenAt, LastRejectedAt: rejection.LastSeenAt,
			})
		}
		if credential.Raw == agentcreds.RawEnv {
			credential.FileVar = rawFileVar(applied, b.sandboxID, credential.EnvVar)
		}
		out = append(out, credential)
	}
	return out, nil
}

// rawFileVar is the variable the environment read names the file of the value
// delivered in envVar in: agentcreds.RawFileVar's, unless a credential of the
// sandbox is delivered in a variable of that name, which keeps it; then none.
func rawFileVar(doc secretsDoc, sandboxID, envVar string) string {
	name := agentcreds.RawFileVar(envVar)
	if _, ok := doc.Environment[sandboxID][name]; ok {
		return ""
	}
	for _, raw := range doc.Raw[sandboxID] {
		if raw.EnvName == name {
			return ""
		}
	}
	return name
}

// Environment answers with every variable a credential is delivered in for
// this sandbox, and the sentinel delivered there, as the running proxy last
// took SecretsFile (secretsDoc.Environment). A sentinel is a placeholder only
// this sandbox's egress exchanges, never the credential; the sandbox already
// holds each one in its secret environment, which this re-reads for a process
// started before it changed. A variable whose sentinel the proxy does not
// swap yet is left out: handed to a process, it would be sent unswapped (ADR
// 26-12-04-514 §3).
//
// A raw secret delivered in a file (ADR 26-10-27-840) is its variable and the
// file's path, which is all its variable ever holds. One delivered as its
// value is never its variable, since the value is the one thing this never
// hands a process that asks; it is agentcreds.RawFileVar's variable and the
// same file's path, so a process started before it arrived — a running
// harness's tool calls — can still read it (ADR 26-12-01-794). That name
// gives way to a variable a credential is delivered in.
func (b *credentialBroker) Environment(context.Context) (map[string]string, error) {
	doc := b.policy.appliedDoc()
	env := map[string]string{}
	for name, sentinel := range doc.Environment[b.sandboxID] {
		if slices.Contains(doc.Clients[b.sandboxID], sentinel) {
			env[name] = sentinel
		}
	}
	for _, raw := range doc.Raw[b.sandboxID] {
		switch raw.Delivery {
		case sandboxconfig.RawDeliveryFile:
			env[raw.EnvName] = sandboxconfig.RawSecretPath(raw.EnvName)
		case sandboxconfig.RawDeliveryEnv:
			if name := rawFileVar(doc, b.sandboxID, raw.EnvName); name != "" {
				env[name] = sandboxconfig.RawSecretPath(raw.EnvName)
			}
		}
	}
	return env, nil
}

func (b *credentialBroker) Request(ctx context.Context, body agentcreds.RequestBody) (agentcreds.RequestStatus, error) {
	doc, err := b.controlPlan.createRequest(ctx, createCredentialRequestDoc{
		SandboxID:       b.sandboxID,
		Name:            body.Name,
		SSHIdentity:     body.SSHIdentity,
		EnvVar:          body.EnvVar,
		Add:             body.Add,
		Hosts:           body.Hosts,
		Routes:          body.Routes,
		Policies:        body.Policies,
		Delegate:        body.Delegate,
		Justification:   body.Justification,
		GrantTTLSeconds: body.GrantTTLSeconds,
	})
	if err != nil {
		return agentcreds.RequestStatus{}, b.forSandbox(ctx, err)
	}
	return b.statusWithDelivery(doc), nil
}

func (b *credentialBroker) RequestStatus(ctx context.Context, requestID string) (agentcreds.RequestStatus, error) {
	doc, err := b.controlPlan.requestStatus(ctx, b.sandboxID, requestID)
	if err != nil {
		return agentcreds.RequestStatus{}, b.forSandbox(ctx, err)
	}
	return b.statusWithDelivery(doc), nil
}

func (b *credentialBroker) statusWithDelivery(doc credentialRequestStatusDoc) agentcreds.RequestStatus {
	status := doc.protocol()
	applied := b.policy.appliedDoc()
	if status.Use != nil && status.Use.Credential != nil && status.Use.Credential.Raw == agentcreds.RawEnv {
		credential := status.Use.Credential
		credential.FileVar = rawFileVar(applied, b.sandboxID, credential.EnvVar)
	}
	// A use part granted is delivered once the proxy holds its grant (ADR
	// 26-12-04-514 §2); a delegate part delivers nothing to the sandbox.
	if use := doc.Use; use != nil && use.Status == agentcreds.StatusGranted && use.BindingID != "" && use.BindingRevision != "" {
		mark := []grantMark{{binding: use.BindingID, revision: use.BindingRevision}}
		if awaiting := undelivered(applied, b.sandboxID, use.EnvVar, use.Raw, use.SSHIdentity, mark); awaiting != "" {
			status.Undelivered(status.Use, awaiting)
		}
	}
	return status
}

// awaitingProxy is what a grant the proxy does not hold yet waits on, as the
// sandbox is told it.
const awaitingProxy = "the pool's egress proxy has not taken up this grant yet; it is applied within seconds of the control plane sending it, and the control plane retries a pool it could not reach"

// grantMark is one grant as the control plane names it: a binding at a
// revision (secretroute.Grant.Binding).
type grantMark struct {
	binding, revision string
}

// undelivered says what a credential granted to sandboxID in envVar, raw
// as raw (empty for a sentinel), still waits on before the proxy delivers
// it, or nothing once doc — SecretsFile as the proxy last took it — holds
// each grant marks names (ADR 26-12-04-514 §2): on a sentinel delivered in
// that variable, for a raw grant on the raw sentinel for that variable
// and delivery, or for an SSH identity (ssh) on an identity handle the
// sandbox holds. With no marks, from a control plane that names none, there
// is nothing to look for, and nothing is held back.
func undelivered(doc secretsDoc, sandboxID, envVar, raw string, ssh bool, marks []grantMark) string {
	delivers := func(sentinel string) bool {
		if ssh {
			_, ok := doc.SSH[sandboxID][sentinel]
			return ok
		}
		if raw != "" {
			held, ok := doc.Raw[sandboxID][sentinel]
			return ok && held.EnvName == envVar && held.Delivery == raw
		}
		if !slices.Contains(doc.Clients[sandboxID], sentinel) {
			return false
		}
		// The variable's sentinel, when SecretsFile names one: a harness
		// secret read from a file is kept out of the environment it holds.
		published, ok := doc.Environment[sandboxID][envVar]
		return !ok || published == sentinel
	}
	for _, mark := range marks {
		held := false
		for sentinel, grants := range doc.Routes[sandboxID] {
			if held = delivers(sentinel) && slices.ContainsFunc(grants, func(grant secretroute.Grant) bool {
				return grant.Binding == mark.binding && grant.Revision == mark.revision
			}); held {
				break
			}
		}
		if !held {
			return awaitingProxy
		}
	}
	return ""
}

// protocol is the status as the sandbox is answered with it: each part the
// request has, and what the sandbox now holds under one once granted.
func (d credentialRequestStatusDoc) protocol() agentcreds.RequestStatus {
	return agentcreds.RequestStatus{
		RequestID: d.RequestID,
		Status:    d.Status,
		Message:   d.Message,
		Use:       d.Use.protocol(agentcreds.PurposeUse),
		Delegate:  d.Delegate.protocol(agentcreds.PurposeDelegate),
	}
}

func (d *credentialRequestPartStatusDoc) protocol(purpose string) *agentcreds.PartStatus {
	if d == nil {
		return nil
	}
	part := &agentcreds.PartStatus{Status: d.Status}
	if d.Status == agentcreds.StatusGranted {
		part.GrantedAs = d.GrantedAs
		part.Credential = &agentcreds.Credential{
			Name:        d.Name,
			SSHIdentity: d.SSHIdentity,
			EnvVar:      d.EnvVar,
			Hosts:       d.Hosts,
			Purpose:     purpose,
			Raw:         d.Raw,
			ExpiresAt:   d.ExpiresAt,
		}
	}
	return part
}
