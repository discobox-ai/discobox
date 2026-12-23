package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/apiroute"
	"github.com/discobox-ai/discobox/cli/internal/github"
	"github.com/discobox-ai/discobox/cli/internal/refreshcmd"
	"github.com/discobox-ai/discobox/cli/internal/tui"
	"github.com/discobox-ai/discobox/internal/hostid"
	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

// The window's half of the credential inbox: the requests waiting on a person,
// the secrets one of them can be answered with, and the two answers.
//
// Everything here is the same API the `discobox secret` commands use. The
// window adds no shortcut of its own — an approval is the same act however it
// is made, and a second path to it that skipped a check would be the one worth
// exploiting.

// CredentialRequests returns the pending requests on every server the window
// lists, newest first, each naming its server (ADR 0131 §1).
//
// It is polled on the listing's beat, and on the listing's terms: a server that
// is slow is left in flight rather than waited on, and one that fails has
// nothing waiting on it as far as the window can tell. That is said where its
// discoboxes are when the listing failed too. A server that lists and refuses
// this call alone is not called out: its requests are missing until it answers
// again, which is the cost of not reporting a polled failure on every beat. Each request is on the same leash the listing puts
// its requests on (pollTimeout): long enough that a slow server's answer still
// arrives, short enough that a request which will never come back is not left
// outstanding for the life of the window.
func (d *apiDataSource) CredentialRequests(ctx context.Context) ([]tui.CredentialRequest, error) {
	if d.servers == nil {
		ctx, cancel := context.WithTimeout(ctx, pollTimeout)
		defer cancel()
		return d.requestsHere(ctx)
	}
	pollEveryServer(ctx, d, func(s *tuiServer) *serverPoll[tui.CredentialRequest] { return &s.requests },
		func(ctx context.Context, source *apiDataSource) ([]tui.CredentialRequest, error) {
			return source.requestsHere(ctx)
		})

	d.mu.Lock()
	defer d.mu.Unlock()
	var out []tui.CredentialRequest
	// A request two servers both list is one server registered under two
	// addresses, and is listed once, under the first — as its discobox is.
	seen := map[string]bool{}
	for _, s := range d.servers {
		for _, req := range s.requests.last {
			if seen[req.ID] {
				continue
			}
			seen[req.ID] = true
			req.Server = s.name
			out = append(out, req)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// answered tells the inbox poll of the server named that one of its requests
// has just been answered, which is what the window re-reads the inbox for. The
// request goes from what the poll holds, and anything it had in flight — asked
// before the answer — is discarded when it lands, so the mark and the banner
// go with the request however slow the server is to list again.
func (d *apiDataSource) answered(server, requestID string) {
	if d.servers == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.servers {
		if s.name == server {
			stale(&s.requests, func(r tui.CredentialRequest) bool { return r.ID == requestID })
			return
		}
	}
}

// requestsHere is this data source's own server's pending requests, credential
// and trust alike: the server's inbox read (ADR 0149 §7), so each beat still
// makes one call to it.
func (d *apiDataSource) requestsHere(ctx context.Context) ([]tui.CredentialRequest, error) {
	res, err := d.client.ListApprovalRequests(ctx, apiclientgen.ListApprovalRequestsParams{
		ProjectId: d.projectID,
		Status:    apiclientgen.NewOptListApprovalRequestsStatus(apiclientgen.ListApprovalRequestsStatusPending),
	})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListApprovalRequestsBody](res)
	if err != nil {
		return nil, err
	}
	out := make([]tui.CredentialRequest, 0, len(body.GetApprovalRequests()))
	for _, item := range body.GetApprovalRequests() {
		if req, ok := item.ApiAccess.Get(); ok && item.Kind == apiclientgen.ApprovalRequestKindApiAccess {
			out = append(out, tui.CredentialRequest{ID: req.ID, SandboxID: req.RequesterSandboxId, Created: req.CreatedAt, Justification: terminalSafe(req.Justification), APIAccess: true})
		}
		if adoption, ok := item.Adoption.Get(); ok && item.Kind == apiclientgen.ApprovalRequestKindAdoption {
			out = append(out, tui.CredentialRequest{ID: adoption.ID, SandboxID: adoption.RequesterSandboxId, Created: adoption.CreatedAt, Justification: terminalSafe(adoption.Justification), Adoption: &tui.AdoptionAsk{
				ChildID: terminalSafe(adoption.ChildSandboxId), ChildName: terminalSafe(adoption.ChildName.Or("")), RequesterID: terminalSafe(adoption.RequesterSandboxId), RequesterName: terminalSafe(adoption.RequesterName.Or("")), CurrentParentID: terminalSafe(adoption.CurrentParentSandboxId.Or("none")), ReadOnly: adoption.ReadOnly.Or(false),
			}})
		}
		if credential, ok := item.Credential.Get(); ok && item.Kind == apiclientgen.ApprovalRequestKindCredential {
			out = append(out, toTUICredentialRequest(credential))
		}
		if trust, ok := item.Trust.Get(); ok && item.Kind == apiclientgen.ApprovalRequestKindTrust {
			out = append(out, toTUITrustRequest(trust))
		}
		if refresh, ok := item.Refresh.Get(); ok && item.Kind == apiclientgen.ApprovalRequestKindRefresh {
			out = append(out, toTUIRefreshRequest(refresh))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// SecretRejections is what the window knows does not work: credentials an
// upstream refused that their server could not renew (ADR 0132), on every
// server the window lists, the way the credential inbox is (ADR 0131 §1).
func (d *apiDataSource) SecretRejections(ctx context.Context) ([]tui.SecretRejection, error) {
	if d.servers == nil {
		ctx, cancel := context.WithTimeout(ctx, pollTimeout)
		defer cancel()
		return d.rejectionsHere(ctx)
	}
	pollEveryServer(ctx, d, func(s *tuiServer) *serverPoll[tui.SecretRejection] { return &s.rejections },
		func(ctx context.Context, source *apiDataSource) ([]tui.SecretRejection, error) {
			return source.rejectionsHere(ctx)
		})

	d.mu.Lock()
	defer d.mu.Unlock()
	var out []tui.SecretRejection
	// A server registered under two addresses lists the same rows twice; they
	// are kept once, under the first, as its discoboxes and requests are.
	seen := map[string]bool{}
	for _, s := range d.servers {
		for _, rejection := range s.rejections.last {
			key := rejection.SecretID + "\x00" + rejection.Host
			if seen[key] {
				continue
			}
			seen[key] = true
			rejection.Server = s.name
			out = append(out, rejection)
		}
	}
	return out, nil
}

// rejectionsHere is one server's refused credentials.
func (d *apiDataSource) rejectionsHere(ctx context.Context) ([]tui.SecretRejection, error) {
	res, err := d.client.ListSecretRejections(ctx, apiclientgen.ListSecretRejectionsParams{ProjectId: d.projectID})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListSecretRejectionsBody](res)
	if err != nil {
		return nil, err
	}
	rejections := body.GetSecretRejections()
	out := make([]tui.SecretRejection, 0, len(rejections))
	for _, r := range rejections {
		// The host is the one a discobox's request went to, and the names
		// are whoever made the secret and the harness: the window and
		// `discobox notify` draw them as given, so they arrive escaped
		// (cli/REVIEW.md).
		out = append(out, tui.SecretRejection{
			SecretID:          r.SecretId,
			SecretName:        terminalSafe(strings.TrimSpace(r.SecretName.Or(""))),
			SecretType:        string(r.SecretType.Or("")),
			Host:              terminalSafe(strings.TrimSpace(r.Host)),
			Reason:            string(r.Reason),
			EnvName:           terminalSafe(strings.TrimSpace(r.EnvName.Or(""))),
			SandboxID:         strings.TrimSpace(r.SandboxId.Or("")),
			HarnessConfigID:   strings.TrimSpace(r.HarnessConfigId.Or("")),
			HarnessConfigName: terminalSafe(strings.TrimSpace(r.HarnessConfigName.Or(""))),
			HarnessConfigIDs:  r.HarnessConfigIds,
			FirstSeen:         r.FirstSeenAt,
			LastSeen:          r.LastSeenAt,
		})
	}
	return out, nil
}

func toTUICredentialRequest(r apimodel.SecretRequest) tui.CredentialRequest {
	req := tui.CredentialRequest{
		SSHIdentity: r.SshIdentity.Or(false),
		ID:          r.ID,
		SandboxID:   strings.TrimSpace(r.SandboxId.Or("")),
		// The name, variable, routes and reason are the asking agent's own
		// words, and the window draws what it is given: they arrive escaped
		// (cli/REVIEW.md).
		Name:          terminalSafe(strings.TrimSpace(r.Name.Or(""))),
		EnvVar:        terminalSafe(strings.TrimSpace(r.EnvName.Or(""))),
		Justification: terminalSafeMultiline(strings.TrimSpace(r.Justification.Or(""))),
		AskedTTL:      agentcreds.AskedGrantTTL(r.TtlSeconds.Or(0)),
		Created:       r.CreatedAt,
	}
	if use, ok := r.Use.Get(); ok {
		req.Use = tuiRequestPart(use)
	}
	if delegate, ok := r.Delegate.Get(); ok {
		req.Delegate = tuiRequestPart(delegate)
	}
	req.Raw = requestJSON(&r)
	return req
}

// tuiRequestPart is one part of a request as the window draws it: its routes,
// and its roles grouped by document. Every name, description and argument in
// a role is the asking discobox's, escaped here as its routes are
// (cli/REVIEW.md).
func tuiRequestPart(part apimodel.SecretRequestPart) *tui.RequestPart {
	out := &tui.RequestPart{Routes: tuiRoutes(part.Routes), Add: part.Add.Or(false)}
	for _, role := range partRoles(part) {
		role.Name = terminalSafe(role.Name)
		role.Description = terminalSafe(role.Description)
		for i, args := range role.Args {
			safe := make(map[string]string, len(args))
			for name, value := range args {
				safe[terminalSafe(name)] = terminalSafe(value)
			}
			role.Args[i] = safe
		}
		for i, name := range role.Unused {
			role.Unused[i] = terminalSafe(name)
		}
		for i := range role.Routes {
			role.Routes[i] = terminalSafeRoute(role.Routes[i])
		}
		out.Roles = append(out.Roles, role)
	}
	return out
}

// toTUIRefreshRequest is a refresh request as the inbox holds it: an item
// whose answer is a new value for a token the project already holds, or a
// dismissal (ADR 26-10-27-880 §1).
func toTUIRefreshRequest(r apimodel.SecretRefreshRequest) tui.CredentialRequest {
	return tui.CredentialRequest{
		ID:        r.ID,
		SandboxID: strings.TrimSpace(r.SandboxId.Or("")),
		Name:      terminalSafe(strings.TrimSpace(r.SecretName.Or(r.SecretId))),
		Created:   r.CreatedAt,
		Raw:       requestJSON(&r),
		Refresh:   &tui.RefreshAsk{SecretID: r.SecretId, Cause: string(r.Cause)},
	}
}

// tuiRoutes are routes as the window holds them, escaped: a request's are the
// asking agent's, and a child binding's come from the discobox that asked or
// delegated (cli/REVIEW.md).
func tuiRoutes(routes []apimodel.SecretRoute) []secretroute.Route {
	out := apiroute.Routes(routes)
	for i := range out {
		out[i] = terminalSafeRoute(out[i])
	}
	return out
}

// terminalSafeRoute is route with every word in it escaped: hosts, methods,
// paths, the GraphQL fields and MCP tools, and the body and message places
// it names, with their conditions.
func terminalSafeRoute(route secretroute.Route) secretroute.Route {
	safe := func(words []string) []string {
		var out []string
		for _, word := range words {
			out = append(out, terminalSafe(word))
		}
		return out
	}
	route.Hosts, route.Methods, route.Paths = safe(route.Hosts), safe(route.Methods), safe(route.Paths)
	if route.GraphQL != nil {
		route.GraphQL = &secretroute.GraphQL{Operations: safe(route.GraphQL.Operations), Fields: safe(route.GraphQL.Fields)}
	}
	if route.MCP != nil {
		route.MCP = &secretroute.MCP{Tools: safe(route.MCP.Tools)}
	}
	if route.Body != nil {
		route.Body = &secretroute.Body{Places: safe(route.Body.Places)}
	}
	if route.WebSocket != nil {
		ws := &secretroute.WebSocket{}
		for _, place := range route.WebSocket.Places {
			next := secretroute.MessagePlace{At: terminalSafe(place.At)}
			for name, value := range place.When {
				if next.When == nil {
					next.When = map[string]json.RawMessage{}
				}
				next.When[terminalSafe(name)] = json.RawMessage(terminalSafe(string(value)))
			}
			ws.Places = append(ws.Places, next)
		}
		route.WebSocket = ws
	}
	if route.Git != nil {
		route.Git = &secretroute.Git{Operations: safe(route.Git.Operations)}
	}
	return route
}

// requestJSON is a request as the server sent it, for the window to show.
// Nearly all of it is text a discobox wrote, which a JSON encoder passes
// through but for C0 controls, so it is written terminal-safe. v is a
// pointer: the generated types encode themselves only through their pointer
// methods, and a value is encoded field by field, which fails on an unset
// optional and leaves the window with nothing to show.
func requestJSON(v any) string {
	var raw bytes.Buffer
	if writeTerminalSafeJSON(&raw, v) != nil {
		return ""
	}
	return strings.TrimRight(raw.String(), "\n")
}

// toTUITrustRequest is a trust request as the inbox holds it: an item whose
// answer is a pin rather than a secret.
func toTUITrustRequest(r apimodel.HostTrustRequest) tui.CredentialRequest {
	ask := &tui.TrustAsk{}
	for _, cert := range r.ObservedChain.Or(nil) {
		ask.Chain = append(ask.Chain, toTUITrustCertificate(cert))
	}
	if supplied, ok := r.SuppliedCA.Get(); ok {
		ca := toTUITrustCertificate(supplied)
		ask.SuppliedCA = &ca
	}
	ask.DefaultPin = defaultTrustPin(*ask)
	req := tui.CredentialRequest{
		ID:            r.ID,
		SandboxID:     r.SandboxId,
		Host:          terminalSafe(r.Host),
		Justification: terminalSafeMultiline(strings.TrimSpace(r.Justification.Or(""))),
		AskedTTL:      agentcreds.AskedGrantTTL(r.GrantTTLSeconds.Or(0)),
		Created:       r.CreatedAt,
		Trust:         ask,
	}
	return req
}

func toTUITrustCertificate(cert apimodel.ObservedCertificate) tui.TrustCertificate {
	return tui.TrustCertificate{
		Subject:    cert.Subject,
		Issuer:     cert.Issuer,
		Names:      append(cert.DnsNames.Or(nil), cert.Ips.Or(nil)...),
		NotBefore:  cert.NotBefore,
		NotAfter:   cert.NotAfter,
		SHA256:     cert.SHA256,
		SPKISHA256: cert.SpkiSha256,
		IsCA:       cert.IsCA.Or(false),
		SelfSigned: cert.SelfSigned.Or(false),
	}
}

// defaultTrustPin is the pin the server takes when an approval names none —
// the supplied CA, then a self-signed CA in the chain, then the leaf's key —
// so the window offers first what `discobox trust request approve` would
// pin without --pin.
func defaultTrustPin(ask tui.TrustAsk) tui.TrustPin {
	if ask.SuppliedCA != nil {
		return tui.TrustPin{Kind: tui.TrustPinCA, SHA256: ask.SuppliedCA.SHA256}
	}
	for i := len(ask.Chain) - 1; i >= 0; i-- {
		if cert := ask.Chain[i]; cert.IsCA && cert.SelfSigned {
			return tui.TrustPin{Kind: tui.TrustPinCA, SHA256: cert.SHA256}
		}
	}
	if len(ask.Chain) == 0 {
		return tui.TrustPin{}
	}
	return tui.TrustPin{Kind: tui.TrustPinLeafSPKI, SHA256: ask.Chain[0].SPKISHA256}
}

// ApproveTrustRequest pins the chosen certificate for the asking discobox.
// The lifetime is always sent: a trust always lapses.
func (d *apiDataSource) ApproveTrustRequest(ctx context.Context, server string, approval tui.TrustApproval) error {
	window := d
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	body := &apimodel.ApproveTrustRequestBody{}
	body.SetGrantTTLSeconds(apiclientgen.NewOptInt64(approval.TTLSeconds))
	body.SetPin(apiclientgen.NewOptTrustPin(apimodel.TrustPin{Kind: apiclientgen.TrustPinKind(approval.Pin.Kind), SHA256: approval.Pin.SHA256}))
	res, err := d.client.ApproveTrustRequest(ctx, body, apiclientgen.ApproveTrustRequestParams{
		ProjectId: d.projectID,
		RequestId: approval.RequestID,
	})
	if err != nil {
		return err
	}
	if _, err := expectResponse[apimodel.HostTrustRequest](res); err != nil {
		return err
	}
	window.answered(server, approval.RequestID)
	return nil
}

// DenyTrustRequest answers a trust request no, with the person's message to
// the box, if any.
func (d *apiDataSource) DenyTrustRequest(ctx context.Context, server, requestID, message string) error {
	window := d
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := d.client.DenyTrustRequest(ctx, denyBody(message), apiclientgen.DenyTrustRequestParams{
		ProjectId: d.projectID,
		RequestId: requestID,
	})
	if err != nil {
		return err
	}
	if err := expectNoContent[apiclientgen.DenyTrustRequestNoContent](res); err != nil {
		return err
	}
	window.answered(server, requestID)
	if message != "" {
		return checkDenyMessageKept(ctx, d.client, d.projectID, deniedTrustRequest, requestID)
	}
	return nil
}

// Secrets returns one server's secrets, without values.
func (d *apiDataSource) Secrets(ctx context.Context, server string) ([]tui.Secret, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return nil, err
	}
	res, err := d.client.ListSecrets(ctx, apiclientgen.ListSecretsParams{ProjectId: d.projectID})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListSecretsBody](res)
	if err != nil {
		return nil, err
	}
	secrets := sortedByRecency(body.GetSecrets(), func(s apimodel.Secret) time.Time { return s.UpdatedAt })
	out := make([]tui.Secret, 0, len(secrets))
	for _, s := range secrets {
		row := tui.Secret{
			ID:       s.ID,
			Name:     terminalSafe(s.Name),
			Type:     string(s.Type),
			MaxTTL:   time.Duration(s.MaxBindingTTLSeconds) * time.Second,
			AllowRaw: s.AllowRaw.Or(false),
			Created:  s.CreatedAt,
			Updated:  s.UpdatedAt,
		}
		if oauth, ok := s.OAuth.Get(); ok {
			stored := tui.SecretRenewal{
				TokenURL: strings.TrimSpace(oauth.TokenUrl.Or("")),
				ClientID: strings.TrimSpace(oauth.ClientId.Or("")),
				Scopes:   oauth.Scopes.Or(nil),
			}
			row.OAuth = &tui.SecretOAuth{
				TokenURL:         terminalSafe(stored.TokenURL),
				ClientID:         terminalSafe(stored.ClientID),
				SubscriptionType: terminalSafe(strings.TrimSpace(oauth.SubscriptionType.Or(""))),
				Refreshable:      oauth.Refreshable.Or(false),
				Stored:           stored,
			}
			for _, scope := range stored.Scopes {
				row.OAuth.Scopes = append(row.OAuth.Scopes, terminalSafe(scope))
			}
			if expires := oauth.AccessTokenExpiresAt.Or(0); expires > 0 {
				row.OAuth.AccessTokenExpiresAt = time.UnixMilli(expires).UTC()
			}
		}
		row.Routes = apiroute.Routes(s.Routes.Or(nil))
		for _, routes := range s.RouteConstraints {
			row.RouteConstraints = append(row.RouteConstraints, tuiRoutes(routes))
		}
		row.Format = s.Format.Or("")
		row.FormatSet = s.FormatSet.Or(false)
		row.RefreshCommand = s.RefreshCommand.Or(nil)
		row.ValueTTL = time.Duration(s.TtlSeconds.Or(0)) * time.Second
		if staleAt, ok := s.StaleAt.Get(); ok {
			row.StaleAt = staleAt
		}
		if plan, ok := tuiSecretPlan(s); ok {
			row.Plan = &plan
		}
		out = append(out, row)
	}
	return out, nil
}

// CreateSecret stores a credential typed into the approval dialog.
func (d *apiDataSource) CreateSecret(ctx context.Context, server string, secret tui.NewSecret) (tui.Secret, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return tui.Secret{}, err
	}
	kind := strings.TrimSpace(secret.Type)
	if kind == "" {
		kind = "token"
	}
	secretType, err := createSecretBodyType(kind)
	if err != nil {
		return tui.Secret{}, err
	}
	body := &apimodel.CreateSecretBody{Name: strings.TrimSpace(secret.Name), Type: secretType}
	// Always sent, zero included: zero is the answer "bindings of this may
	// last forever", and leaving it out would take the server's default.
	body.SetMaxBindingTTLSeconds(apiclientgen.NewOptInt64(secret.MaxTTLSeconds))
	body.Value = secretValueBody(secret.Value)
	if secret.ValueTTLSeconds != nil {
		body.SetTtlSeconds(apiclientgen.NewOptInt64(*secret.ValueTTLSeconds))
	}
	if len(secret.Routes) > 0 {
		body.SetRoutes(apiclientgen.NewOptNilSecretRouteInputArray(apiroute.Inputs(secret.Routes)))
	}
	if format := strings.TrimSpace(secret.Format); format != "" {
		body.SetFormat(apiclientgen.NewOptString(format))
	}
	// A token got from a command starts with a value, which the command is run
	// here for, as `discobox secret create --refresh-command` does
	// (ADR 26-09-25-122 §2).
	if len(secret.RefreshCommand) > 0 {
		body.SetRefreshCommand(apiclientgen.NewOptNilStringArray(secret.RefreshCommand))
		if strings.TrimSpace(secret.Value.Token) == "" {
			token, err := refreshcmd.Run(ctx, secret.RefreshCommand)
			if err != nil {
				return tui.Secret{}, err
			}
			body.Value = secretValueBody(tui.SecretValue{Token: token})
		}
	}

	res, err := d.client.CreateSecret(ctx, body, apiclientgen.CreateSecretParams{ProjectId: d.projectID})
	if err != nil {
		return tui.Secret{}, err
	}
	created, err := expectResponse[apimodel.Secret](res)
	if err != nil {
		return tui.Secret{}, err
	}
	return tui.Secret{
		ID:     created.ID,
		Name:   created.Name,
		Type:   string(created.Type),
		MaxTTL: time.Duration(created.MaxBindingTTLSeconds) * time.Second,
	}, nil
}

// secretValueBody is a credential's material on the wire. The optional halves
// are sent only when they are there: an empty refresh token on a token secret
// is not a field the server has any use for.
func secretValueBody(value tui.SecretValue) apimodel.SecretValue {
	body := apimodel.SecretValue{Token: apiclientgen.NewOptString(value.Token)}
	if value.RefreshToken != "" {
		body.SetRefreshToken(apiclientgen.NewOptString(value.RefreshToken))
	}
	if value.TokenURL != "" {
		body.SetTokenUrl(apiclientgen.NewOptString(value.TokenURL))
	}
	if value.ClientID != "" {
		body.SetClientId(apiclientgen.NewOptString(value.ClientID))
	}
	if len(value.Scopes) > 0 {
		body.SetScopes(apiclientgen.NewOptNilStringArray(value.Scopes))
	}
	return body
}

// UpdateSecret changes what a secret says about itself, in one call. Every
// field the update names is set even when it is empty or zero — an unset field
// changes nothing, so clearing the routes and lifting a limit both have to be
// said rather than left out — and every field it does not name is left out.
func (d *apiDataSource) UpdateSecret(ctx context.Context, server, secretID string, update tui.SecretUpdate) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	body := &apimodel.UpdateSecretBody{}
	if update.Name != nil {
		body.SetName(apiclientgen.NewOptString(strings.TrimSpace(*update.Name)))
	}
	if update.MaxTTLSeconds != nil {
		body.SetMaxBindingTTLSeconds(apiclientgen.NewOptInt64(*update.MaxTTLSeconds))
	}
	if update.Value != nil {
		body.SetValue(apiclientgen.NewOptSecretValue(secretValueBody(*update.Value)))
	}
	if update.RefreshCommand != nil {
		body.SetRefreshCommand(apiclientgen.NewOptNilStringArray(*update.RefreshCommand))
	}
	if update.ValueTTLSeconds != nil {
		body.SetTtlSeconds(apiclientgen.NewOptInt64(*update.ValueTTLSeconds))
	}
	if update.Format != nil {
		body.SetFormat(apiclientgen.NewOptString(strings.TrimSpace(*update.Format)))
	}
	if update.Routes != nil {
		body.SetRoutes(apiclientgen.NewOptNilSecretRouteInputArray(apiroute.Inputs(*update.Routes)))
	}
	res, err := d.client.UpdateSecret(ctx, body, apiclientgen.UpdateSecretParams{
		ProjectId: d.projectID,
		SecretId:  secretID,
	})
	if err != nil {
		return err
	}
	_, err = expectResponse[apimodel.Secret](res)
	return err
}

// gitHubLoginTimeout bounds the check that gh is logged in: it is asked while
// a person waits for the credential card, and a logged-in gh answers at once.
const gitHubLoginTimeout = 5 * time.Second

// GitHubLogin is this machine's gh login command, when it prints a token here.
func (d *apiDataSource) GitHubLogin(ctx context.Context) []string {
	ctx, cancel := context.WithTimeout(ctx, gitHubLoginTimeout)
	defer cancel()
	if !github.LoggedIn(ctx) {
		return nil
	}
	return github.LoginCommand()
}

// HeldGrants are the grants applying in one variable of a discobox, from its
// resolved bindings (ADR 26-11-03-329 §5).
func (d *apiDataSource) HeldGrants(ctx context.Context, server, sandboxID, envVar string) ([]tui.HeldGrant, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return nil, err
	}
	res, err := d.client.ListBoundSecrets(ctx, apiclientgen.ListBoundSecretsParams{
		ProjectId:  d.projectID,
		TargetKind: apiclientgen.ListBoundSecretsTargetKindSandbox,
		Target:     apiclientgen.NewOptString(sandboxID),
	})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListBoundSecretsBody](res)
	if err != nil {
		return nil, err
	}
	var out []tui.HeldGrant
	for _, bound := range body.BoundSecrets {
		if !bound.Use || bound.EnvVar.Or("") != envVar || bound.NotApplied.Or("") != "" {
			continue
		}
		grant := tui.HeldGrant{
			BindingID:  bound.BindingId,
			SecretID:   bound.SecretId,
			SecretName: terminalSafe(bound.SecretName.Or("")),
			Adds:       bound.Adds.Or(false),
			From:       string(bound.From),
			Routes:     tuiRoutes(grantRoutes(bound)),
		}
		if expires, ok := bound.ExpiresAt.Get(); ok {
			grant.Expires = expires
		}
		out = append(out, grant)
	}
	return out, nil
}

// ApproveCredentialRequest makes the binding that answers a request.
func (d *apiDataSource) ApproveCredentialRequest(ctx context.Context, server string, approval tui.Approval) error {
	window := d
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	// The lifetime is always sent, zero included: zero is a binding that never
	// expires, and leaving it out would ask the server for the secret's own
	// limit instead — a different binding from the one the window said it was
	// making.
	// Each part the request has is answered, approve or deny: the server
	// refuses an answer that leaves one out (ADR 26-11-02-022 §4).
	body := &apimodel.ApproveSecretRequestBody{SecretId: apiclientgen.NewOptString(approval.SecretID)}
	decide := func(answer, raw, as, scope string, routes []secretroute.Route) apiclientgen.OptSecretRequestPartDecision {
		part := apimodel.SecretRequestPartDecision{Decision: apiclientgen.SecretRequestPartDecisionDecision(answer)}
		if answer == tui.PartApprove {
			part.TtlSeconds = apiclientgen.NewOptInt64(approval.TTLSeconds)
			if scope != "" {
				part.Scope = apiclientgen.NewOptSecretRequestPartDecisionScope(apiclientgen.SecretRequestPartDecisionScope(scope))
			}
			// Edited routes go with the requested-routes scope, the only one
			// the server takes them under.
			if routes != nil {
				part.Routes = apiroute.Inputs(routes)
			}
			if raw != "" {
				part.Raw = apiclientgen.NewOptSecretRequestPartDecisionRaw(apiclientgen.SecretRequestPartDecisionRaw(raw))
			}
			if as != "" {
				part.As = apiclientgen.NewOptSecretRequestPartDecisionAs(apiclientgen.SecretRequestPartDecisionAs(as))
			}
		}
		return apiclientgen.NewOptSecretRequestPartDecision(part)
	}
	if approval.Use != "" {
		body.Use = decide(approval.Use, approval.Raw, approval.UseAs, approval.UseScope, approval.UseRoutes)
		if part, ok := body.Use.Get(); ok && approval.Use == tui.PartApprove && approval.Replaces != "" {
			part.Replaces = apiclientgen.NewOptString(approval.Replaces)
			body.Use = apiclientgen.NewOptSecretRequestPartDecision(part)
		}
	}
	if approval.Delegate != "" {
		body.Delegate = decide(approval.Delegate, "", "", approval.DelegateScope, approval.DelegateRoutes)
	}
	res, err := d.client.ApproveSecretRequest(ctx, body, apiclientgen.ApproveSecretRequestParams{
		ProjectId: d.projectID,
		RequestId: approval.RequestID,
	})
	if err != nil {
		return err
	}
	if _, err := expectResponse[apimodel.SecretRequest](res); err != nil {
		return err
	}
	window.answered(server, approval.RequestID)
	return nil
}

// RefreshSecret answers a refresh request with a new value: the output of the
// token's command, run here, or the value a person entered. The command is
// run on this machine because this is where the person who agreed to it is
// (ADR 26-09-25-122 §5).
func (d *apiDataSource) RefreshSecret(ctx context.Context, server string, renewal tui.Renewal) error {
	window := d
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	body := &apimodel.RefreshSecretBody{Value: renewal.Value, Via: apiclientgen.RefreshSecretBodyViaEntered}
	if len(renewal.Command) > 0 {
		value, err := refreshcmd.Run(ctx, renewal.Command)
		if err != nil {
			return err
		}
		body.Value = value
		body.Via = apiclientgen.RefreshSecretBodyViaCommand
		body.SetCommand(apiclientgen.NewOptNilStringArray(renewal.Command))
	}
	if renewal.RequestID != "" {
		body.SetRequestId(apiclientgen.NewOptString(renewal.RequestID))
	}
	if renewal.Session {
		body.SetSession(apiclientgen.NewOptBool(true))
	}
	if id, err := hostid.Get(); err == nil {
		body.SetClientHost(apiclientgen.NewOptString(id))
	}
	res, err := d.client.RefreshSecret(ctx, body, apiclientgen.RefreshSecretParams{
		ProjectId: d.projectID,
		SecretId:  renewal.SecretID,
	})
	if err != nil {
		return err
	}
	// The one conflict the route answers is a request somebody else answered
	// first, which the window treats as renewed.
	if problem, ok := res.(*apiclientgen.ErrorModelStatusCode); ok && problem.StatusCode == http.StatusConflict {
		window.answered(server, renewal.RequestID)
		return tui.ErrAlreadyAnswered
	}
	if _, err := expectResponse[apimodel.Secret](res); err != nil {
		return err
	}
	window.answered(server, renewal.RequestID)
	return nil
}

// DenyCredentialRequest answers a request no, with the person's message to
// the box, if any.
func (d *apiDataSource) DenyCredentialRequest(ctx context.Context, server, requestID, message string) error {
	window := d
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := d.client.DenySecretRequest(ctx, denyBody(message), apiclientgen.DenySecretRequestParams{
		ProjectId: d.projectID,
		RequestId: requestID,
	})
	if err != nil {
		return err
	}
	if err := expectNoContent[apiclientgen.DenySecretRequestNoContent](res); err != nil {
		return err
	}
	window.answered(server, requestID)
	if message != "" {
		return checkDenyMessageKept(ctx, d.client, d.projectID, deniedSecretRequest, requestID)
	}
	return nil
}

// DismissRefresh closes a refresh request without writing a value.
func (d *apiDataSource) DismissRefresh(ctx context.Context, server, requestID string) error {
	window := d
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := d.client.DismissSecretRefreshRequest(ctx, apiclientgen.DismissSecretRefreshRequestParams{
		ProjectId: d.projectID,
		RequestId: requestID,
	})
	if err != nil {
		return err
	}
	if _, err := expectResponse[apimodel.SecretRefreshRequest](res); err != nil {
		return err
	}
	window.answered(server, requestID)
	return nil
}

// Bindings lists the bindings on one box, or the entire project.
func (d *apiDataSource) Bindings(ctx context.Context, server string, filter tui.BindingFilter) ([]tui.SecretBinding, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return nil, err
	}
	params := apiclientgen.ListSecretBindingsParams{ProjectId: d.projectID}
	if filter.SandboxID != "" {
		params.TargetKind = apiclientgen.NewOptListSecretBindingsTargetKind(apiclientgen.ListSecretBindingsTargetKindSandbox)
		params.Target = apiclientgen.NewOptString(filter.SandboxID)
	}
	if filter.ParentID != "" {
		params.ParentId = apiclientgen.NewOptString(filter.ParentID)
	}
	res, err := d.client.ListSecretBindings(ctx, params)
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListSecretBindingsBody](res)
	if err != nil {
		return nil, err
	}
	bindings := sortedByRecency(body.GetSecretBindings(), func(b apimodel.SecretBinding) time.Time { return b.CreatedAt })
	out := make([]tui.SecretBinding, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, toTUIBinding(b))
	}
	return out, nil
}

func toTUIBinding(b apimodel.SecretBinding) tui.SecretBinding {
	binding := tui.SecretBinding{
		SSHIdentity: b.SshIdentity.Or(false),
		ID:          b.ID,
		SecretID:    b.SecretId,
		SecretName:  terminalSafe(strings.TrimSpace(b.SecretName.Or(""))),
		TargetKind:  string(b.TargetKind),
		TargetID:    b.TargetId,
		Use:         b.Use,
		Delegate:    b.Delegate,
		Adds:        b.Adds.Or(false),
		RawDelivery: string(b.Raw.Or("")),
		// A child binding's variable and routes are the asking or delegating
		// discobox's words, escaped as every string the window draws is.
		EnvVar:    terminalSafe(strings.TrimSpace(b.EnvVar.Or(""))),
		ParentID:  strings.TrimSpace(b.ParentId.Or("")),
		CreatedBy: terminalSafe(strings.TrimSpace(b.CreatedBy.Or(""))),
		Routes:    tuiRoutes(b.Routes),
		Created:   b.CreatedAt,
	}
	if expires, ok := b.ExpiresAt.Get(); ok {
		binding.Expires = expires
	}
	return binding
}

// CreateBinding binds a secret by hand.
func (d *apiDataSource) CreateBinding(ctx context.Context, server string, binding tui.NewBinding) (tui.SecretBinding, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return tui.SecretBinding{}, err
	}
	body := &apimodel.CreateSecretBindingBody{
		Secret:     binding.SecretID,
		TargetKind: apiclientgen.CreateSecretBindingBodyTargetKind(binding.TargetKind),
		Use:        apiclientgen.NewOptBool(binding.Use),
		Delegate:   apiclientgen.NewOptBool(binding.Delegate),
	}
	if binding.TargetID != "" {
		body.SetTarget(apiclientgen.NewOptString(binding.TargetID))
	}
	if binding.EnvVar != "" {
		body.SetEnvVar(apiclientgen.NewOptString(binding.EnvVar))
	}
	if len(binding.Routes) > 0 {
		body.Routes = apiroute.Inputs(binding.Routes)
	}
	// Said even when zero: the window asked how long it lasts and was
	// answered, and zero is the answer "never expires" — dropping it would
	// quietly substitute the secret's limit for what the person chose.
	body.SetTtlSeconds(apiclientgen.NewOptInt64(binding.TTLSeconds))
	res, err := d.client.CreateSecretBinding(ctx, body, apiclientgen.CreateSecretBindingParams{ProjectId: d.projectID})
	if err != nil {
		return tui.SecretBinding{}, err
	}
	created, err := expectResponse[apimodel.SecretBinding](res)
	if err != nil {
		return tui.SecretBinding{}, err
	}
	return toTUIBinding(*created), nil
}

// DeleteBinding takes one binding back, with every binding handed on under
// it, and says how many of those there were.
func (d *apiDataSource) DeleteBinding(ctx context.Context, server, bindingID string) (int, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return 0, err
	}
	res, err := d.client.DeleteSecretBinding(ctx, apiclientgen.DeleteSecretBindingParams{
		ProjectId: d.projectID,
		BindingId: bindingID,
	})
	if err != nil {
		return 0, err
	}
	deleted, err := expectResponse[apimodel.DeleteSecretBindingResponse](res)
	if err != nil {
		return 0, err
	}
	return max(len(deleted.Deleted)-1, 0), nil
}

// DeleteSecret removes a secret and everything standing on it.
func (d *apiDataSource) DeleteSecret(ctx context.Context, server, secretID string) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := d.client.DeleteSecret(ctx, apiclientgen.DeleteSecretParams{
		ProjectId: d.projectID,
		SecretId:  secretID,
	})
	if err != nil {
		return err
	}
	return expectNoContent[apiclientgen.DeleteSecretNoContent](res)
}

func (d *apiDataSource) ApproveAdoptionRequest(ctx context.Context, server, requestID string) error {
	window := d
	source, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := source.client.ApproveAdoptionRequest(ctx, apiclientgen.ApproveAdoptionRequestParams{ProjectId: source.projectID, RequestId: requestID})
	if err != nil {
		return err
	}
	if _, err := expectResponse[apimodel.AdoptionRequest](res); err != nil {
		return err
	}
	window.answered(server, requestID)
	return nil
}

func (d *apiDataSource) DenyAdoptionRequest(ctx context.Context, server, requestID, message string) error {
	window := d
	source, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := source.client.DenyAdoptionRequest(ctx, denyBody(message), apiclientgen.DenyAdoptionRequestParams{ProjectId: source.projectID, RequestId: requestID})
	if err != nil {
		return err
	}
	if err := expectNoContent[apiclientgen.DenyAdoptionRequestNoContent](res); err != nil {
		return err
	}
	window.answered(server, requestID)
	if message != "" {
		return checkDenyMessageKept(ctx, source.client, source.projectID, deniedAdoptionRequest, requestID)
	}
	return nil
}

func (d *apiDataSource) BindingHistory(ctx context.Context, server, secretID string) ([]tui.BindingDecision, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return nil, err
	}
	res, err := d.client.ListSecretBindingEvents(ctx, apiclientgen.ListSecretBindingEventsParams{ProjectId: d.projectID, Secret: apiclientgen.NewOptString(secretID), Limit: apiclientgen.NewOptInt64(100)})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListSecretBindingEventsBody](res)
	if err != nil {
		return nil, err
	}
	out := make([]tui.BindingDecision, 0, len(body.SecretBindingEvents))
	for _, e := range body.SecretBindingEvents {
		decision := tui.BindingDecision{ID: e.ID, Event: string(e.Event), Actor: terminalSafe(e.Actor), BindingID: e.BindingId, At: e.At}
		{
			b := e.Binding
			decision.TargetID = terminalSafe(b.TargetId)
			decision.EnvVar = terminalSafe(b.EnvVar.Or(""))
			decision.ParentID = terminalSafe(b.ParentId.Or(""))
			decision.RequestID = terminalSafe(b.RequestId.Or(""))
			decision.Expires = b.ExpiresAt.Or(time.Time{})
			decision.SecretName = terminalSafe(b.SecretName.Or(b.SecretId))
			if replaced, ok := e.Replaced.Get(); ok {
				decision.ReplacedID = terminalSafe(replaced.ID)
				decision.ReplacedSecret = terminalSafe(replaced.SecretName.Or(replaced.SecretId))
			}
			if receipt, ok := b.Receipt.Get(); ok {
				decision.GrantedBy = terminalSafe(receipt.Actor)
				decision.GrantedAt = receipt.At
				decision.Expires = receipt.ExpiresAt.Or(time.Time{})
				decision.TargetID = terminalSafe(receipt.SandboxId)
				decision.EnvVar = terminalSafe(receipt.EnvVar)
				decision.ParentID = terminalSafe(receipt.ParentId)
				decision.RequestID = terminalSafe(receipt.RequestId.Or(""))
				for _, list := range receipt.RouteLists {
					decision.RouteLists = append(decision.RouteLists, tuiRoutes(list))
				}
			}
		}
		out = append(out, decision)
	}
	return out, nil
}

func (d *apiDataSource) ApproveAPIAccessRequest(ctx context.Context, server, requestID string) error {
	window := d
	source, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := source.client.ApproveAPIAccessRequest(ctx, apiclientgen.ApproveAPIAccessRequestParams{ProjectId: source.projectID, RequestId: requestID})
	if err != nil {
		return err
	}
	if _, err := expectResponse[apimodel.APIAccessRequest](res); err != nil {
		return err
	}
	window.answered(server, requestID)
	return nil
}

func (d *apiDataSource) DenyAPIAccessRequest(ctx context.Context, server, requestID, message string) error {
	window := d
	source, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := source.client.DenyAPIAccessRequest(ctx, denyBody(message), apiclientgen.DenyAPIAccessRequestParams{ProjectId: source.projectID, RequestId: requestID})
	if err != nil {
		return err
	}
	if err := expectNoContent[apiclientgen.DenyAPIAccessRequestNoContent](res); err != nil {
		return err
	}
	window.answered(server, requestID)
	if message != "" {
		return checkDenyMessageKept(ctx, source.client, source.projectID, deniedAPIAccessRequest, requestID)
	}
	return nil
}

// tuiSecretPlan is a secret's plan windows for the console, false when no
// response that spent it reported any.
func tuiSecretPlan(secret apimodel.Secret) (tui.SecretPlan, bool) {
	plan, ok := secret.PlanUsage.Get()
	if !ok || len(plan.Windows) == 0 {
		return tui.SecretPlan{}, false
	}
	out := tui.SecretPlan{ObservedAt: plan.ObservedAt}
	for _, window := range plan.Windows {
		out.Windows = append(out.Windows, modelusage.PlanWindow{
			Name: window.Name, Utilization: window.Utilization, ResetsAt: window.ResetsAt.Or(time.Time{}), Status: window.Status.Or(""),
		})
	}
	return out, true
}
