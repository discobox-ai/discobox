package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

const signInTestConfig = `{"id":"hc_1","projectId":"project-1","slug":"codex","name":"Codex","runCommand":["codex"],"builtIn":true,"revision":4,` +
	`"providers":[` +
	`{"id":"openai","envName":"OPENAI_API_KEY","types":["token","oauth"],"signIn":{"account":"ChatGPT","clientId":"app_x","tokenUrl":"https://auth.example.com/oauth/token","encoding":"form","flow":{"kind":"codex-device-code"}}},` +
	`{"id":"custom","envName":"CUSTOM_API_KEY","types":["token"],"manualRoutes":"bind your own routes"}],` +
	`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`

// signInTestServer answers the harness lookups and records the sign-in or
// sign-out request it is sent.
func signInTestServer(t *testing.T, got *[]string, body *map[string]any) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/harness-configs":
			_, _ = io.WriteString(w, `{"harnessConfigs":[`+signInTestConfig+`]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/harness-configs/hc_1":
			_, _ = io.WriteString(w, signInTestConfig)
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets":
			_, _ = io.WriteString(w, `{"secrets":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/harness-configs/hc_1/sign-ins",
			r.Method == http.MethodDelete && r.URL.Path == "/projects/project-1/harness-configs/hc_1/sign-ins/openai":
			*got = append(*got, r.Method+" "+r.URL.Path)
			if r.Method == http.MethodPost {
				if err := json.NewDecoder(r.Body).Decode(body); err != nil {
					t.Errorf("decode sign-in body: %v", err)
				}
			}
			_, _ = io.WriteString(w, signInTestConfig)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func runHarnessSignInCommand(t *testing.T, server *httptest.Server, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(new(bytes.Buffer))
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1", "admin", "harness"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func TestHarnessLoginSendsAKeyFromStdin(t *testing.T) {
	var got []string
	var body map[string]any
	server := signInTestServer(t, &got, &body)

	out, err := runHarnessSignInCommand(t, server, "sk-test\n", "login", "codex", "openai", "--key-stdin")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if len(got) != 1 || got[0] != "POST /projects/project-1/harness-configs/hc_1/sign-ins" {
		t.Fatalf("requests = %v", got)
	}
	if body["provider"] != "openai" || body["key"] != "sk-test" || body["revision"] != float64(4) {
		t.Fatalf("sign-in body = %v", body)
	}
	if _, ok := body["oauth"]; ok {
		t.Fatalf("a key sign-in sent tokens: %v", body)
	}
	if !strings.Contains(out, "Signed in to openai on Codex") {
		t.Fatalf("output = %q", out)
	}
}

func TestHarnessLoginRefusesAProviderWithoutAFixedDestination(t *testing.T) {
	var got []string
	var body map[string]any
	server := signInTestServer(t, &got, &body)

	_, err := runHarnessSignInCommand(t, server, "sk-test\n", "login", "codex", "custom", "--key-stdin")
	if err == nil || !strings.Contains(err.Error(), "discobox admin secret bind SECRET --harness codex --as CUSTOM_API_KEY") {
		t.Fatalf("err = %v, want the bind hint", err)
	}
	if len(got) != 0 {
		t.Fatalf("a provider with no fixed destination was signed in to: %v", got)
	}
}

func TestHarnessLoginNeedsATerminalForAProvidersOwnLogin(t *testing.T) {
	var got []string
	var body map[string]any
	server := signInTestServer(t, &got, &body)

	_, err := runHarnessSignInCommand(t, server, "", "login", "codex", "openai")
	if err == nil || !strings.Contains(err.Error(), "runs in a terminal") {
		t.Fatalf("err = %v, want a terminal to be needed", err)
	}
	if len(got) != 0 {
		t.Fatalf("requests = %v", got)
	}
}

func TestHarnessLoginRefusesAnEmptyKey(t *testing.T) {
	var got []string
	var body map[string]any
	server := signInTestServer(t, &got, &body)

	_, err := runHarnessSignInCommand(t, server, "  \n", "login", "codex", "openai", "--key-stdin")
	if err == nil || !strings.Contains(err.Error(), "no API key given") {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("requests = %v", got)
	}
}

func TestHarnessLogoutSignsOut(t *testing.T) {
	var got []string
	var body map[string]any
	server := signInTestServer(t, &got, &body)

	out, err := runHarnessSignInCommand(t, server, "", "logout", "codex", "openai")
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	if len(got) != 1 || got[0] != "DELETE /projects/project-1/harness-configs/hc_1/sign-ins/openai" {
		t.Fatalf("requests = %v", got)
	}
	if !strings.Contains(out, "Signed out of openai on Codex") {
		t.Fatalf("output = %q", out)
	}
}

func TestDeclaredSignInKeepsEveryField(t *testing.T) {
	var cfg apimodel.HarnessConfig
	if err := json.Unmarshal([]byte(`{"id":"hc_1","projectId":"p","slug":"s","name":"n","runCommand":["x"],"builtIn":true,"providers":[{"id":"anthropic","envName":"K","types":["oauth"],"signIn":`+
		`{"account":"Claude","clientId":"c1","tokenUrl":"https://t.example.com/token","encoding":"json","scopes":["a","b"],`+
		`"flow":{"kind":"pkce-paste","authorizeUrl":"https://a.example.com/authorize","redirectUri":"https://a.example.com/callback"},`+
		`"claims":{"subscriptionType":{"source":"url","url":"https://a.example.com/profile","path":["account","plan"]},"accountId":{"source":"jwt","field":"id_token","path":["sub"]}}}}],`+
		`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	s, err := declaredSignIn(cfg.Providers[0].SignIn.Value)
	if err != nil {
		t.Fatal(err)
	}
	if s.Account != "Claude" || s.ClientID != "c1" || s.TokenURL != "https://t.example.com/token" || s.Encoding != "json" ||
		strings.Join(s.Scopes, " ") != "a b" || s.Flow.Kind != "pkce-paste" ||
		s.Flow.AuthorizeURL != "https://a.example.com/authorize" || s.Flow.RedirectURI != "https://a.example.com/callback" {
		t.Fatalf("sign-in = %+v", s)
	}
	if c := s.Claims["subscriptionType"]; c.Source != "url" || c.URL != "https://a.example.com/profile" || strings.Join(c.Path, ".") != "account.plan" {
		t.Fatalf("url claim = %+v", c)
	}
	if c := s.Claims["accountId"]; c.Source != "jwt" || c.Field != "id_token" {
		t.Fatalf("jwt claim = %+v", c)
	}
}

// escapingUI fails its confirmation with what a provider might have said.
type escapingUI struct{}

func (escapingUI) Confirm(context.Context, string) (bool, error) {
	return false, errors.New("refused: \x1b]52;c;cGF5bG9hZA==\x07")
}
func (escapingUI) Show(string)                                 {}
func (escapingUI) Ask(context.Context, string) (string, error) { return "", nil }
func (escapingUI) Open(string)                                 {}

func TestSignInErrorsAreEscaped(t *testing.T) {
	// A test declaration's token URL, not a credential.
	//nolint:gosec // G101 reads TokenUrl as a credential.
	declared := apimodel.HarnessSignIn{Account: "Acme", ClientId: "c", TokenUrl: "https://token.example.com/t", Encoding: apiclientgen.HarnessSignInEncodingForm,
		Flow: apimodel.HarnessSignInFlow{Kind: apiclientgen.HarnessSignInFlowKindDeviceCode, DeviceAuthorizationUrl: apiclientgen.NewOptString("https://auth.example.com/d")}}
	_, err := runSignIn(t.Context(), declared, escapingUI{})
	if err == nil || strings.ContainsRune(err.Error(), 0x1b) || !strings.Contains(err.Error(), `\x1b]52`) {
		t.Fatalf("err = %q, want the escape written out", err)
	}
}
