package signin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/harness"
)

// fakeUI answers every question with confirm, and pastes what paste makes
// of the page it was shown.
type fakeUI struct {
	confirm   []bool
	questions []string
	shown     []string
	opened    []string
	paste     func(page string) string
}

func (u *fakeUI) Confirm(_ context.Context, q string) (bool, error) {
	u.questions = append(u.questions, q)
	if len(u.confirm) == 0 {
		return true, nil
	}
	answer := u.confirm[0]
	u.confirm = u.confirm[1:]
	return answer, nil
}
func (u *fakeUI) Show(text string) { u.shown = append(u.shown, text) }
func (u *fakeUI) Open(page string) { u.opened = append(u.opened, page) }
func (u *fakeUI) Ask(context.Context, string) (string, error) {
	return u.paste(u.opened[len(u.opened)-1]), nil
}

// provider is a fake provider: requests is what it was sent, by path.
type provider struct {
	*httptest.Server
	mu       sync.Mutex
	requests map[string][]url.Values
	handle   map[string]func(w http.ResponseWriter, form url.Values)
}

func newProvider(t *testing.T) *provider {
	p := &provider{requests: map[string][]url.Values{}, handle: map[string]func(http.ResponseWriter, url.Values){}}
	p.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		form := url.Values{}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			for k, v := range body {
				form.Set(k, v)
			}
			form.Set("$encoding", "json")
		} else {
			_ = r.ParseForm()
			form = r.PostForm
			form.Set("$encoding", "form")
		}
		form.Set("$authorization", r.Header.Get("Authorization"))
		p.mu.Lock()
		p.requests[r.URL.Path] = append(p.requests[r.URL.Path], form)
		handle := p.handle[r.URL.Path]
		p.mu.Unlock()
		if handle == nil {
			http.NotFound(w, r)
			return
		}
		handle(w, form)
	}))
	t.Cleanup(p.Close)
	return p
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func instant(context.Context, time.Duration) error { return nil }

func jwt(t *testing.T, claims any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestPKCEPasteSignsInWithTheDeclaredClient(t *testing.T) {
	p := newProvider(t)
	p.handle["/token"] = func(w http.ResponseWriter, _ url.Values) {
		answer(w, 200, map[string]any{"access_token": "at", "refresh_token": "rt", "expires_in": 28800, "scope": "a b", "account": map[string]any{"plan": "max"}})
	}
	p.handle["/me"] = func(w http.ResponseWriter, _ url.Values) {
		answer(w, 200, map[string]any{"org": map[string]any{"id": "org-1"}})
	}
	s := harness.SignIn{Account: "Vendor", ClientID: "client-1", TokenURL: p.URL + "/token", Encoding: harness.SignInEncodingJSON, Scopes: []string{"a", "b"},
		Flow: harness.SignInFlow{Kind: harness.SignInPKCEPaste, AuthorizeURL: p.URL + "/authorize", RedirectURI: p.URL + "/callback"},
		Claims: map[string]harness.Claim{
			"subscriptionType": {Source: harness.ClaimFromTokenResponse, Path: []string{"account", "plan"}},
			"orgId":            {Source: harness.ClaimFromURL, URL: p.URL + "/me", Path: []string{"org", "id"}},
		}}
	ui := &fakeUI{paste: func(page string) string {
		u, _ := url.Parse(page)
		q := u.Query()
		if q.Get("client_id") != "client-1" || q.Get("code_challenge_method") != "S256" || q.Get("scope") != "a b" || q.Get("redirect_uri") != p.URL+"/callback" {
			t.Errorf("authorize page = %s", page)
		}
		return "the-code#" + q.Get("state")
	}}
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	got, err := Run(t.Context(), s, ui, Options{Client: p.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "at" || got.RefreshToken != "rt" || !got.ExpiresAt.Equal(now.Add(8*time.Hour)) || strings.Join(got.Scopes, " ") != "a b" ||
		got.Claims["subscriptionType"] != "max" || got.Claims["orgId"] != "org-1" {
		t.Fatalf("result = %+v", got)
	}
	exchange := p.requests["/token"][0]
	if exchange.Get("$encoding") != "json" || exchange.Get("code") != "the-code" || exchange.Get("client_id") != "client-1" || exchange.Get("code_verifier") == "" {
		t.Fatalf("exchange = %v", exchange)
	}
	if p.requests["/me"][0].Get("$authorization") != "Bearer at" {
		t.Fatalf("claim request = %v", p.requests["/me"][0])
	}
	if len(ui.questions) != 1 || !strings.Contains(ui.questions[0], "Vendor") || !strings.Contains(ui.questions[0], p.Listener.Addr().String()) {
		t.Fatalf("questions = %q", ui.questions)
	}
}

// A code pasted from another attempt, or without its state, is never
// exchanged.
func TestPKCEPasteRefusesAnotherAttemptsCode(t *testing.T) {
	p := newProvider(t)
	s := harness.SignIn{Account: "Vendor", ClientID: "c", TokenURL: p.URL + "/token", Encoding: harness.SignInEncodingForm,
		Flow: harness.SignInFlow{Kind: harness.SignInPKCEPaste, AuthorizeURL: p.URL + "/authorize", RedirectURI: p.URL + "/callback"}}
	for _, pasted := range []string{"code#another-state", "code-alone"} {
		ui := &fakeUI{paste: func(string) string { return pasted }}
		if _, err := Run(t.Context(), s, ui, Options{Client: p.Client()}); err == nil {
			t.Fatalf("%q was exchanged", pasted)
		}
	}
	if len(p.requests["/token"]) != 0 {
		t.Fatal("a code was sent to the token endpoint")
	}
}

// Nothing is opened or sent before the person confirms the account and hosts.
func TestNothingIsSentWithoutConfirmation(t *testing.T) {
	p := newProvider(t)
	s := harness.SignIn{Account: "Vendor", ClientID: "c", TokenURL: p.URL + "/token", Encoding: harness.SignInEncodingForm,
		Flow: harness.SignInFlow{Kind: harness.SignInDeviceCode, DeviceAuthorizationURL: p.URL + "/device"}}
	ui := &fakeUI{confirm: []bool{false}}
	if _, err := Run(t.Context(), s, ui, Options{Client: p.Client()}); !errors.Is(err, ErrDeclined) {
		t.Fatalf("declined sign-in = %v", err)
	}
	if len(p.requests) != 0 || len(ui.opened) != 0 {
		t.Fatalf("sent %v, opened %v", p.requests, ui.opened)
	}
}

func TestDeviceCodePollsUntilSignedIn(t *testing.T) {
	p := newProvider(t)
	polls := 0
	p.handle["/device"] = func(w http.ResponseWriter, _ url.Values) {
		answer(w, 200, map[string]any{"device_code": "dc", "user_code": "ABCD-1234", "verification_uri": "https://example.com/device", "interval": 1, "expires_in": 600})
	}
	p.handle["/token"] = func(w http.ResponseWriter, _ url.Values) {
		polls++
		switch polls {
		case 1:
			answer(w, 400, map[string]any{"error": "authorization_pending"})
		case 2:
			answer(w, 400, map[string]any{"error": "slow_down"})
		default:
			// GitHub answers without a refresh token: a token secret.
			answer(w, 200, map[string]any{"access_token": "gho", "token_type": "bearer", "scope": "read:user"})
		}
	}
	s := harness.SignIn{Account: "GitHub", ClientID: "c", TokenURL: p.URL + "/token", Encoding: harness.SignInEncodingForm, Scopes: []string{"read:user"},
		Flow: harness.SignInFlow{Kind: harness.SignInDeviceCode, DeviceAuthorizationURL: p.URL + "/device"}}
	// The page is on a host not yet confirmed, so it is asked about.
	ui := &fakeUI{}
	got, err := Run(t.Context(), s, ui, Options{Client: p.Client(), Sleep: instant})
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "gho" || got.RefreshToken != "" || polls != 3 {
		t.Fatalf("result = %+v after %d polls", got, polls)
	}
	if len(ui.questions) != 2 || !strings.Contains(ui.questions[1], "example.com") {
		t.Fatalf("questions = %q, want the new page's host asked about", ui.questions)
	}
	if form := p.requests["/token"][0]; form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || form.Get("device_code") != "dc" || form.Get("$encoding") != "form" {
		t.Fatalf("poll = %v", form)
	}
	declined := &fakeUI{confirm: []bool{true, false}}
	if _, err := Run(t.Context(), s, declined, Options{Client: p.Client(), Sleep: instant}); !errors.Is(err, ErrDeclined) || len(declined.opened) != 0 {
		t.Fatalf("declining the new page = %v, opened %v", err, declined.opened)
	}
}

func TestCodexDeviceCodeExchangesThePolledCode(t *testing.T) {
	p := newProvider(t)
	polls := 0
	p.handle["/usercode"] = func(w http.ResponseWriter, _ url.Values) {
		answer(w, 200, map[string]any{"device_auth_id": "da", "usercode": "WXYZ", "interval": "1"})
	}
	p.handle["/poll"] = func(w http.ResponseWriter, _ url.Values) {
		polls++
		if polls == 1 {
			answer(w, 403, map[string]any{})
			return
		}
		answer(w, 200, map[string]any{"authorization_code": "ac", "code_verifier": "cv"})
	}
	p.handle["/token"] = func(w http.ResponseWriter, _ url.Values) {
		answer(w, 200, map[string]any{"access_token": "at", "refresh_token": "rt", "id_token": jwt(t, map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-1"}})})
	}
	s := harness.SignIn{Account: "ChatGPT", ClientID: "app", TokenURL: p.URL + "/token", Encoding: harness.SignInEncodingJSON,
		Flow:   harness.SignInFlow{Kind: harness.SignInCodexDeviceCode, DeviceAuthorizationURL: p.URL + "/usercode", VerificationURL: p.URL + "/device", PollURL: p.URL + "/poll", RedirectURI: p.URL + "/callback"},
		Claims: map[string]harness.Claim{"accountId": {Source: harness.ClaimFromJWT, Field: "id_token", Path: []string{"https://api.openai.com/auth", "chatgpt_account_id"}}}}
	got, err := Run(t.Context(), s, &fakeUI{}, Options{Client: p.Client(), Sleep: instant})
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "at" || got.Claims["accountId"] != "acct-1" {
		t.Fatalf("result = %+v", got)
	}
	exchange := p.requests["/token"][0]
	if exchange.Get("$encoding") != "form" || exchange.Get("code") != "ac" || exchange.Get("code_verifier") != "cv" || exchange.Get("redirect_uri") != p.URL+"/callback" {
		t.Fatalf("exchange = %v", exchange)
	}
	if poll := p.requests["/poll"][0]; poll.Get("device_auth_id") != "da" || poll.Get("user_code") != "WXYZ" || poll.Get("$encoding") != "json" {
		t.Fatalf("poll = %v", poll)
	}
}

// A redirect is an answer, never followed: a request reaches only a host the
// person confirmed.
func TestARedirectIsNotFollowed(t *testing.T) {
	p := newProvider(t)
	p.handle["/token"] = func(w http.ResponseWriter, _ url.Values) {
		w.Header().Set("Location", "https://elsewhere.example/token")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	client := p.Client()
	client.CheckRedirect = NewHTTPClient().CheckRedirect
	s := harness.SignIn{Account: "Vendor", ClientID: "c", TokenURL: p.URL + "/token", Encoding: harness.SignInEncodingForm,
		Flow: harness.SignInFlow{Kind: harness.SignInPKCEPaste, AuthorizeURL: p.URL + "/authorize", RedirectURI: p.URL + "/callback"}}
	ui := &fakeUI{paste: func(page string) string {
		u, _ := url.Parse(page)
		return "c#" + u.Query().Get("state")
	}}
	if _, err := Run(t.Context(), s, ui, Options{Client: client}); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("a redirected exchange = %v", err)
	}
}

func TestTheClientRefusesAnAddressThatIsNotPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "192.168.0.1": false, "172.16.0.1": false, "169.254.169.254": false,
		"100.64.0.1": false, "::1": false, "fe80::1": false, "fd00::1": false, "::ffff:127.0.0.1": false, "0.0.0.0": false,
		"64:ff9b::a00:1": false, "240.0.0.1": false,
	} {
		err := refuseNonPublic("tcp", net.JoinHostPort(addr, "443"), nil)
		if got := err == nil; got != want {
			t.Errorf("dial to %s refused = %v, want %v", addr, err, !want)
		}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := NewHTTPClient().Do(req)
	if err == nil {
		res.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("a loopback request = %v", err)
	}
}

// failingTransport fails every request, as a network that does not reach the
// provider does.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection reset")
}

// A request that fails says the sign-in never goes through the shell's proxy,
// only when the shell sets one, and never names the proxy.
func TestAFailedRequestSaysTheProxyIsNotUsed(t *testing.T) {
	// A test declaration's token URL, not a credential.
	//nolint:gosec // G101 reads TokenURL as a credential.
	s := harness.SignIn{Account: "Vendor", ClientID: "c", TokenURL: "https://auth.example.com/token", Encoding: harness.SignInEncodingForm,
		Flow: harness.SignInFlow{Kind: harness.SignInDeviceCode, DeviceAuthorizationURL: "https://auth.example.com/device"}}
	client := &http.Client{Transport: failingTransport{}}
	for proxy, want := range map[string]bool{"": false, "http://proxy.example.com:3128": true} {
		t.Setenv("HTTPS_PROXY", proxy)
		t.Setenv("https_proxy", proxy)
		_, err := Run(t.Context(), s, &fakeUI{confirm: []bool{true}}, Options{Client: client})
		if err == nil || strings.Contains(err.Error(), "never through the proxy") != want {
			t.Errorf("HTTPS_PROXY=%q: %v", proxy, err)
		}
		if err != nil && strings.Contains(err.Error(), "proxy.example.com") {
			t.Errorf("the error names the proxy, which can hold a password: %v", err)
		}
	}
}

// Hosts names every host a sign-in reaches, claim URLs included.
func TestHostsNamesEveryHost(t *testing.T) {
	//nolint:gosec // G101 reads TokenURL as a credential; these are example hosts.
	s := harness.SignIn{TokenURL: "https://token.example/t", Flow: harness.SignInFlow{Kind: harness.SignInCodexDeviceCode,
		DeviceAuthorizationURL: "https://auth.example/d", VerificationURL: "https://page.example/v", PollURL: "https://auth.example/p", RedirectURI: "https://auth.example/cb"},
		Claims: map[string]harness.Claim{"x": {Source: harness.ClaimFromURL, URL: "https://claims.example/me"}}}
	if got := strings.Join(Hosts(s), " "); got != "page.example auth.example token.example claims.example" {
		t.Fatalf("hosts = %s", got)
	}
}
