// Package signin runs a harness provider's sign-in from the client, as the
// harness's bundle declares it (ADR 26-12-15-359 §2, ADR 26-11-19-641): one
// of three fixed protocols, every URL, client ID and scope from the
// declaration. It holds no provider-specific code and no list of approved
// grants. Before it opens a page or sends a request, it shows the person
// the account and every host it will reach and asks them to confirm; a
// verification page the provider names on a host not yet shown is confirmed
// before it opens.
package signin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/discobox-ai/discobox/harness"
)

// UI is how a sign-in talks to the person.
type UI interface {
	// Confirm asks a yes-or-no question; no is false and no error.
	Confirm(ctx context.Context, question string) (bool, error)
	// Show tells the person something, such as a page to open and a code.
	Show(text string)
	// Ask reads one line the person pastes.
	Ask(ctx context.Context, prompt string) (string, error)
	// Open opens a page in the person's browser, if it can; Show has
	// already said where.
	Open(rawURL string)
}

// Result is what a sign-in returned, as the server takes it.
type Result struct {
	AccessToken  string
	RefreshToken string
	// ExpiresAt is zero when the provider did not say.
	ExpiresAt time.Time
	// Scopes are what the provider granted, else what was asked for.
	Scopes []string
	// Claims are the declaration's claims, by name, that were found.
	Claims map[string]string
}

// Options are a sign-in's dependencies.
type Options struct {
	// Client defaults to NewHTTPClient.
	Client *http.Client
	// Now and Sleep default to the clock's.
	Now   func() time.Time
	Sleep func(context.Context, time.Duration) error
}

// ErrDeclined is a sign-in the person said no to.
var ErrDeclined = errors.New("sign-in declined")

// maxResponse bounds every response read.
const maxResponse = 1 << 20

// Hosts are every host a sign-in reaches, in the order the declaration names
// them: the pages the person opens, the endpoints the client calls, and the
// claim URLs. The redirect URI is the page a pkce-paste login ends on.
func Hosts(s harness.SignIn) []string {
	var out []string
	add := func(raw string) {
		if raw == "" {
			return
		}
		if u, err := url.Parse(raw); err == nil && u.Host != "" && !slices.Contains(out, u.Host) {
			out = append(out, u.Host)
		}
	}
	add(s.Flow.AuthorizeURL)
	add(s.Flow.VerificationURL)
	add(s.Flow.RedirectURI)
	add(s.Flow.DeviceAuthorizationURL)
	add(s.Flow.PollURL)
	add(s.TokenURL)
	names := make([]string, 0, len(s.Claims))
	for name := range s.Claims {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		add(s.Claims[name].URL)
	}
	return out
}

// Run signs in to s. It validates the declaration first, then asks the
// person to confirm the account and hosts.
func Run(ctx context.Context, s harness.SignIn, ui UI, opts Options) (Result, error) {
	if err := s.Validate(); err != nil {
		return Result{}, fmt.Errorf("the harness declares this sign-in wrongly: %w", err)
	}
	r := runner{s: s, ui: ui, client: opts.Client, now: opts.Now, sleep: opts.Sleep, confirmed: Hosts(s)}
	if r.client == nil {
		r.client = NewHTTPClient()
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.sleep == nil {
		r.sleep = sleep
	}
	ok, err := ui.Confirm(ctx, fmt.Sprintf("Sign in with %s? This reaches %s.", s.Account, strings.Join(r.confirmed, ", ")))
	if err != nil {
		return Result{}, err
	}
	if !ok {
		return Result{}, ErrDeclined
	}
	var tokens map[string]any
	switch s.Flow.Kind {
	case harness.SignInPKCEPaste:
		tokens, err = r.pkcePaste(ctx)
	case harness.SignInDeviceCode:
		tokens, err = r.deviceCode(ctx)
	case harness.SignInCodexDeviceCode:
		tokens, err = r.codexDeviceCode(ctx)
	default:
		err = fmt.Errorf("sign-in flow %q is not one this client runs", s.Flow.Kind)
	}
	if err != nil {
		return Result{}, err
	}
	return r.result(ctx, tokens)
}

type runner struct {
	s         harness.SignIn
	ui        UI
	client    *http.Client
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error
	confirmed []string
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// random is n random bytes, base64url without padding.
func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (r *runner) pkcePaste(ctx context.Context) (map[string]any, error) {
	verifier, state := random(32), random(32)
	challenge := sha256.Sum256([]byte(verifier))
	page, err := url.Parse(r.s.Flow.AuthorizeURL)
	if err != nil {
		return nil, err
	}
	q := page.Query()
	q.Set("response_type", "code")
	q.Set("client_id", r.s.ClientID)
	q.Set("redirect_uri", r.s.Flow.RedirectURI)
	if len(r.s.Scopes) > 0 {
		q.Set("scope", strings.Join(r.s.Scopes, " "))
	}
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	page.RawQuery = q.Encode()
	r.ui.Show(fmt.Sprintf("Open this page and sign in with %s:\n\n  %s\n\nThen paste the code the last page shows.", r.s.Account, page))
	r.ui.Open(page.String())
	pasted, err := r.ui.Ask(ctx, "Code: ")
	if err != nil {
		return nil, err
	}
	code, got, err := pastedCode(pasted)
	if err != nil {
		return nil, err
	}
	if got != state {
		return nil, errors.New("the pasted code is from another sign-in attempt; start again")
	}
	return r.token(ctx, r.s.Encoding, map[string]string{
		"grant_type":    "authorization_code",
		"code":          code,
		"redirect_uri":  r.s.Flow.RedirectURI,
		"client_id":     r.s.ClientID,
		"code_verifier": verifier,
		"state":         state,
	})
}

// pastedCode reads what a person pastes after a pkce-paste login: the code
// and state as code#state, or the page's whole URL.
func pastedCode(pasted string) (code, state string, err error) {
	pasted = strings.TrimSpace(pasted)
	if u, perr := url.Parse(pasted); perr == nil && u.Scheme != "" {
		code, state = u.Query().Get("code"), u.Query().Get("state")
	} else {
		code, state, _ = strings.Cut(pasted, "#")
	}
	if code == "" || state == "" {
		return "", "", errors.New("paste the code with its state, as the page shows it (code#state), or the page's address")
	}
	return code, state, nil
}

func (r *runner) deviceCode(ctx context.Context) (map[string]any, error) {
	form := map[string]string{"client_id": r.s.ClientID}
	if len(r.s.Scopes) > 0 {
		form["scope"] = strings.Join(r.s.Scopes, " ")
	}
	device, status, err := r.post(ctx, r.s.Flow.DeviceAuthorizationURL, harness.SignInEncodingForm, form)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, providerError("device authorization", status, device)
	}
	deviceCode, _ := device["device_code"].(string)
	userCode, _ := device["user_code"].(string)
	page, _ := device["verification_uri"].(string)
	if deviceCode == "" || userCode == "" || page == "" {
		return nil, errors.New("the provider's device authorization answered without a device code, user code and page")
	}
	if err := r.confirmPage(ctx, page); err != nil {
		return nil, err
	}
	r.ui.Show(fmt.Sprintf("Open this page and enter the code %s:\n\n  %s", userCode, page))
	r.ui.Open(page)
	interval := seconds(device["interval"], 5, time.Hour)
	deadline := r.now().Add(seconds(device["expires_in"], 900, time.Hour))
	for {
		if err := r.sleep(ctx, interval); err != nil {
			return nil, err
		}
		if r.now().After(deadline) {
			return nil, errors.New("the code expired before the sign-in finished; start again")
		}
		tokens, status, err := r.post(ctx, r.s.TokenURL, harness.SignInEncodingForm, map[string]string{
			"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
			"device_code": deviceCode,
			"client_id":   r.s.ClientID,
		})
		if err != nil {
			return nil, err
		}
		switch e, _ := tokens["error"].(string); e {
		case "":
			if status == http.StatusOK {
				return tokens, nil
			}
			return nil, providerError("sign-in", status, tokens)
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "expired_token":
			return nil, errors.New("the code expired before the sign-in finished; start again")
		case "access_denied":
			return nil, errors.New("the sign-in was denied")
		default:
			return nil, providerError("sign-in", status, tokens)
		}
	}
}

func (r *runner) codexDeviceCode(ctx context.Context) (map[string]any, error) {
	device, status, err := r.post(ctx, r.s.Flow.DeviceAuthorizationURL, harness.SignInEncodingJSON, map[string]string{"client_id": r.s.ClientID})
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, providerError("device authorization", status, device)
	}
	id, _ := device["device_auth_id"].(string)
	userCode, _ := device["user_code"].(string)
	if userCode == "" {
		userCode, _ = device["usercode"].(string)
	}
	if id == "" || userCode == "" {
		return nil, errors.New("the provider's device authorization answered without a device ID and user code")
	}
	page := r.s.Flow.VerificationURL
	r.ui.Show(fmt.Sprintf("Open this page and enter the code %s:\n\n  %s", userCode, page))
	r.ui.Open(page)
	interval := seconds(device["interval"], 5, time.Hour)
	deadline := r.now().Add(15 * time.Minute)
	for {
		if err := r.sleep(ctx, interval); err != nil {
			return nil, err
		}
		if r.now().After(deadline) {
			return nil, errors.New("the code expired before the sign-in finished; start again")
		}
		answer, status, err := r.post(ctx, r.s.Flow.PollURL, harness.SignInEncodingJSON, map[string]string{"device_auth_id": id, "user_code": userCode})
		if err != nil {
			return nil, err
		}
		if status == http.StatusForbidden || status == http.StatusNotFound {
			continue
		}
		if status != http.StatusOK {
			return nil, providerError("sign-in", status, answer)
		}
		code, _ := answer["authorization_code"].(string)
		verifier, _ := answer["code_verifier"].(string)
		if code == "" || verifier == "" {
			return nil, errors.New("the provider answered the sign-in without an authorization code and verifier")
		}
		return r.token(ctx, harness.SignInEncodingForm, map[string]string{
			"grant_type":    "authorization_code",
			"code":          code,
			"redirect_uri":  r.s.Flow.RedirectURI,
			"client_id":     r.s.ClientID,
			"code_verifier": verifier,
		})
	}
}

// confirmPage asks before opening a page the provider named, unless its host
// was among those the person confirmed.
func (r *runner) confirmPage(ctx context.Context, page string) error {
	if err := harness.ValidatePublicURL(page); err != nil {
		return fmt.Errorf("the provider named a page that is not one to open: %w", err)
	}
	u, _ := url.Parse(page)
	if slices.Contains(r.confirmed, u.Host) {
		return nil
	}
	ok, err := r.ui.Confirm(ctx, fmt.Sprintf("The provider asks you to open a page on %s, which was not among the hosts you confirmed. Open it?", u.Host))
	if err != nil {
		return err
	}
	if !ok {
		return ErrDeclined
	}
	r.confirmed = append(r.confirmed, u.Host)
	return nil
}

func (r *runner) token(ctx context.Context, encoding string, fields map[string]string) (map[string]any, error) {
	tokens, status, err := r.post(ctx, r.s.TokenURL, encoding, fields)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, providerError("token exchange", status, tokens)
	}
	return tokens, nil
}

// post sends fields to target in encoding and reads a JSON object back,
// whatever the status. A redirect is an answer, never followed.
func (r *runner) post(ctx context.Context, target, encoding string, fields map[string]string) (map[string]any, int, error) {
	var body []byte
	contentType := "application/json"
	if encoding == harness.SignInEncodingForm {
		values := url.Values{}
		for k, v := range fields {
			values.Set(k, v)
		}
		body, contentType = []byte(values.Encode()), "application/x-www-form-urlencoded"
	} else {
		var err error
		if body, err = json.Marshal(fields); err != nil {
			return nil, 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	return r.do(req)
}

func (r *runner) do(req *http.Request) (map[string]any, int, error) {
	resp, err := r.client.Do(req)
	if err != nil {
		err = fmt.Errorf("reach %s: %w", req.URL.Host, err)
		// The client takes no proxy, so that its address check holds for the
		// provider and not for a proxy. Where the shell names one, its
		// network may reach the provider only through it: say so.
		if proxy, perr := httpproxy.FromEnvironment().ProxyFunc()(req.URL); perr == nil && proxy != nil {
			err = fmt.Errorf("%w; a sign-in connects to the provider directly, never through the proxy this shell sets, so it needs a network that reaches the provider", err)
		}
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, 0, fmt.Errorf("read %s's answer: %w", req.URL.Host, err)
	}
	if len(raw) > maxResponse {
		return nil, 0, fmt.Errorf("%s answered with more than %d bytes", req.URL.Host, maxResponse)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, resp.StatusCode, fmt.Errorf("%s answered with a redirect, which a sign-in does not follow", req.URL.Host)
	}
	out := map[string]any{}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if media == "application/x-www-form-urlencoded" {
		values, err := url.ParseQuery(string(raw))
		if err == nil {
			for k := range values {
				out[k] = values.Get(k)
			}
		}
		return out, resp.StatusCode, nil
	}
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &out) != nil && resp.StatusCode == http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("%s answered with something other than a JSON object", req.URL.Host)
	}
	return out, resp.StatusCode, nil
}

// providerError says what a provider answered, by its OAuth error code and
// description alone: a body can echo what was sent.
func providerError(step string, status int, body map[string]any) error {
	code, _ := body["error"].(string)
	description, _ := body["error_description"].(string)
	if runes := []rune(description); len(runes) > 200 {
		description = string(runes[:200])
	}
	switch {
	case code != "" && description != "":
		return fmt.Errorf("the provider refused the %s (%d): %s: %s", step, status, code, description)
	case code != "":
		return fmt.Errorf("the provider refused the %s (%d): %s", step, status, code)
	}
	return fmt.Errorf("the provider refused the %s (%d)", step, status)
}

// seconds reads a duration in seconds a provider sent as a number or a
// numeric string, else fallback seconds; at least a second and at most most.
func seconds(v any, fallback int, most time.Duration) time.Duration {
	n := float64(fallback)
	switch v := v.(type) {
	case float64:
		n = v
	case string:
		if parsed, err := strconv.ParseFloat(v, 64); err == nil {
			n = parsed
		}
	}
	if n < 1 {
		n = 1
	}
	if n > most.Seconds() {
		return most
	}
	return time.Duration(n * float64(time.Second))
}

func (r *runner) result(ctx context.Context, tokens map[string]any) (Result, error) {
	access, _ := tokens["access_token"].(string)
	if access == "" {
		return Result{}, errors.New("the provider answered without an access token")
	}
	out := Result{AccessToken: access, Claims: map[string]string{}}
	out.RefreshToken, _ = tokens["refresh_token"].(string)
	// A token's lifetime is the provider's: Anthropic's is 8 hours, Codex's
	// days. Capped only where a time.Duration still holds it.
	if expires := seconds(tokens["expires_in"], 0, 100*365*24*time.Hour); tokens["expires_in"] != nil && expires > time.Second {
		out.ExpiresAt = r.now().Add(expires).UTC().Truncate(time.Second)
	}
	if scope, _ := tokens["scope"].(string); scope != "" {
		out.Scopes = strings.Fields(scope)
	} else {
		out.Scopes = slices.Clone(r.s.Scopes)
	}
	names := make([]string, 0, len(r.s.Claims))
	for name := range r.s.Claims {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		value, err := r.claim(ctx, r.s.Claims[name], tokens, access)
		if err != nil {
			return Result{}, fmt.Errorf("read the sign-in's %s: %w", name, err)
		}
		if value != "" {
			out.Claims[name] = value
		}
	}
	return out, nil
}

// jwtPayload is the decoded payload of a JWT, and whether jwt is one. Its
// signature is not checked: the token came from the token endpoint itself.
func jwtPayload(jwt string) (any, bool) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, false
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false
	}
	return payload, true
}

// claim reads one declared claim; "" when the document has no such value.
func (r *runner) claim(ctx context.Context, c harness.Claim, tokens map[string]any, access string) (string, error) {
	var doc any
	switch c.Source {
	case harness.ClaimFromTokenResponse:
		doc = tokens
	case harness.ClaimFromJWT:
		jwt, _ := tokens[c.Field].(string)
		payload, ok := jwtPayload(jwt)
		if !ok {
			return "", nil
		}
		doc = payload
	case harness.ClaimFromURL:
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("Accept", "application/json")
		body, status, err := r.do(req)
		if err != nil {
			return "", err
		}
		if status != http.StatusOK {
			return "", providerError("claim's request", status, body)
		}
		doc = body
	default:
		return "", fmt.Errorf("unsupported claim source %q", c.Source)
	}
	for _, key := range c.Path {
		object, ok := doc.(map[string]any)
		if !ok {
			return "", nil
		}
		doc = object[key]
	}
	switch v := doc.(type) {
	case string:
		return v, nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case bool:
		return strconv.FormatBool(v), nil
	}
	return "", nil
}
