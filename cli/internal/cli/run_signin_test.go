package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

const (
	signedOutWarning  = "the server's words about a missing login"
	otherWarning      = "something else to know"
	signInProjectPath = "/projects/project-1"
)

// signInServer is a server whose one harness, codex, takes an API key or a
// token in GATEWAY_TOKEN. Its zero value is signed out, to a caller who may
// not sign in.
type signInServer struct {
	maySignIn bool
	// older is a server with no sign-in states route.
	older bool
	// alsoLogin gives the provider a login of its own beside its API key.
	alsoLogin bool

	mu        sync.Mutex
	signedIn  bool
	refused   int // how many sign-ins it refuses first
	asked     []string
	created   int
	atCreate  bool // whether it was signed in at the create
	providers []string
}

func (s *signInServer) start(t *testing.T) string {
	serveSSH := preparePromptCreateSSHSync(t)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		config := `{"id":"hc_default","projectId":"project-1","name":"Codex","slug":"codex","builtIn":true,"revision":3,"runCommand":[],` +
			`"providers":[{"id":"openai","envName":"OPENAI_API_KEY","types":["token"],"routes":[{"hosts":["api.openai.com"]}]},` +
			`{"id":"unrelated","envName":"OTHER_KEY","types":["token"],"routes":[{"hosts":["other.example"]}]}],` +
			`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
		if s.alsoLogin {
			config = strings.Replace(config, `"types":["token"],`, `"types":["token","oauth"],"signIn":{"account":"ChatGPT","clientId":"c","tokenUrl":"https://t.example.com","encoding":"form","flow":{"kind":"codex-device-code"}},`, 1)
		}
		switch path := strings.TrimPrefix(r.URL.Path, "/api"); {
		case path == signInProjectPath+"/harness-sign-in-states" && !s.older:
			s.asked = append(s.asked, r.URL.RawQuery)
			state := map[string]any{"harnessConfigId": "hc_default", "state": "signedIn", "unmet": []any{}, "clientSignIn": false, "maySignIn": s.maySignIn}
			if !s.signedIn && !strings.Contains(r.URL.RawQuery, "variable=OPENAI_API_KEY") {
				state["state"], state["clientSignIn"], state["warning"] = "signedOut", true, signedOutWarning
				state["unmet"] = []any{map[string]any{"variables": []string{"OPENAI_API_KEY", "GATEWAY_TOKEN"}}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"states": []any{state}})
		case path == signInProjectPath+"/harness-sign-in-states":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"title":"Not Found","status":404}`))
		case path == signInProjectPath+"/harness-configs/hc_default":
			_, _ = w.Write([]byte(config))
		case path == signInProjectPath+"/secrets":
			_, _ = w.Write([]byte(`{"secrets":[]}`))
		case path == signInProjectPath+"/harness-configs/hc_default/sign-ins":
			body, _ := io.ReadAll(r.Body)
			s.providers = append(s.providers, string(body))
			if s.refused > 0 {
				s.refused--
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"title":"Conflict","status":409,"detail":"harness configuration changed"}`))
				return
			}
			s.signedIn = true
			_, _ = w.Write([]byte(config))
		case r.Method == http.MethodPost && path == signInProjectPath+"/sandboxes":
			s.created++
			s.atCreate = s.signedIn
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"` + runJSONSandboxID + `","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"warnings":["` + signedOutWarning + `","` + otherWarning + `"],"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:00Z"}`))
		default:
			if !serveSSH(w, r) {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
			}
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// keyed is one step at the terminal: what to wait to see, then what to type.
type keyed struct{ see, keys string }

// runAtTerminal runs args on a terminal of its own, playing steps on it, and
// answers with everything the terminal showed.
func runAtTerminal(t *testing.T, steps []keyed, args ...string) (string, error) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	master, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty available: %v", err)
	}
	defer master.Close()
	if err := pty.Setsize(tty, &pty.Winsize{Rows: 30, Cols: 120}); err != nil {
		t.Fatal(err)
	}
	// The create's own question about SSH aliases comes last.
	steps = append(slices.Clone(steps), keyed{"SSH aliases", down + enter})
	shown := make(chan string, 1)
	go func() {
		var all, unread bytes.Buffer
		buff := make([]byte, 4096)
		for {
			n, err := master.Read(buff)
			all.Write(buff[:n])
			unread.Write(buff[:n])
			if len(steps) > 0 && strings.Contains(unread.String(), steps[0].see) {
				unread.Reset()
				_, _ = master.Write([]byte(steps[0].keys))
				steps = steps[1:]
			}
			if err != nil {
				shown <- all.String()
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := NewRootCommand()
	cmd.SetIn(tty)
	cmd.SetOut(tty)
	cmd.SetErr(tty)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(ctx)
	_ = tty.Close()
	select {
	case out := <-shown:
		return out, err
	case <-time.After(5 * time.Second):
		_ = master.Close()
		return <-shown, err
	}
}

func detachedRun(url string, more ...string) []string {
	return append([]string{"--server", url, "--project", "project-1", "run", "-d", "--no-source"}, more...)
}

const (
	down  = "\x1b[B"
	enter = "\r"
)

// Signing in leads, so Enter signs in, and the discobox is made once the
// harness has its login.
func TestRunSignsInThenCreates(t *testing.T) {
	s := &signInServer{maySignIn: true}
	out, err := runAtTerminal(t, []keyed{{"Codex is not signed in", enter}, {"API key for openai", "sk-typed" + enter}}, detachedRun(s.start(t))...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if s.created != 1 || !s.atCreate {
		t.Fatalf("created %d, signed in by then %v; want one discobox on the login\n%s", s.created, s.atCreate, out)
	}
	if len(s.providers) != 1 || !strings.Contains(s.providers[0], `"openai"`) || !strings.Contains(s.providers[0], "sk-typed") {
		t.Fatalf("sign-ins = %q, want the one provider that meets the need, with the key typed", s.providers)
	}
}

// A provider with a login of its own that also takes an API key is offered as
// both, there being no --key to give the question.
func TestRunOffersTheAPIKeyBesideALogin(t *testing.T) {
	s := &signInServer{maySignIn: true, alsoLogin: true}
	out, err := runAtTerminal(t, []keyed{
		{"Codex is not signed in", enter}, {"Sign in to which provider?", down + enter}, {"API key for openai", "sk-typed" + enter},
	}, detachedRun(s.start(t))...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if s.created != 1 || !s.atCreate || len(s.providers) != 1 || !strings.Contains(s.providers[0], "sk-typed") {
		t.Fatalf("created %d, sign-ins %q; want one discobox on the key typed\n%s", s.created, s.providers, out)
	}
	for _, id := range []string{"sign-in", "openai key", "openai login"} {
		if strings.Contains(out, id) {
			t.Errorf("a question shows its own ID %q:\n%s", id, out)
		}
	}
}

// A sign-in that fails asks again rather than creating or giving up, and
// launching anyway is not told what it was just asked about.
func TestRunAsksAgainAfterAFailedSignInAndLaunchesAnyway(t *testing.T) {
	s := &signInServer{maySignIn: true, refused: 1}
	out, err := runAtTerminal(t, []keyed{
		{"Codex is not signed in", enter},
		{"API key for openai", "sk-typed" + enter},
		{"Codex is not signed in", down + enter},
	}, detachedRun(s.start(t))...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if s.created != 1 || s.atCreate {
		t.Fatalf("created %d, signed in %v; want one discobox without a login", s.created, s.atCreate)
	}
	if !strings.Contains(out, "not signed in: ") || !strings.Contains(out, "harness configuration changed") {
		t.Errorf("the terminal does not say why the sign-in failed:\n%s", out)
	}
	if strings.Contains(out, signedOutWarning) {
		t.Errorf("the create repeats what the person just answered:\n%s", out)
	}
	if got := strings.Count(out, otherWarning); got != 1 {
		t.Errorf("the create's other warning was said %d times, want once:\n%s", got, out)
	}
}

func TestRunCancelledAtTheSignInCreatesNothing(t *testing.T) {
	for name, keys := range map[string]string{"cancel": down + down + enter, "esc": "\x1b"} {
		t.Run(name, func(t *testing.T) {
			s := &signInServer{maySignIn: true}
			out, err := runAtTerminal(t, []keyed{{"Codex is not signed in", keys}}, detachedRun(s.start(t))...)
			if err == nil || s.created != 0 {
				t.Fatalf("err = %v, created %d; want nothing created\n%s", err, s.created, out)
			}
		})
	}
}

// Somebody who may not sign in is offered no sign-in, and Enter launches.
func TestRunOffersNoSignInToSomebodyWhoMayNot(t *testing.T) {
	s := &signInServer{}
	out, err := runAtTerminal(t, []keyed{{"Codex is not signed in", enter}}, detachedRun(s.start(t))...)
	if err != nil || s.created != 1 || len(s.providers) != 0 {
		t.Fatalf("err = %v, created %d, sign-ins %q; want the discobox alone\n%s", err, s.created, s.providers, out)
	}
	if !strings.Contains(out, "project admin") {
		t.Errorf("the question does not say who can sign in:\n%s", out)
	}
}

// Nothing is asked when the harness has what it needs, when the run brings it,
// or when the server can't say.
func TestRunDoesNotAskWithNothingToOffer(t *testing.T) {
	for name, tt := range map[string]struct {
		server *signInServer
		args   []string
	}{
		"signed in":        {server: &signInServer{signedIn: true, maySignIn: true}},
		"the run's secret": {server: &signInServer{maySignIn: true}, args: []string{"--secret", "OPENAI_API_KEY=sk-secret-value"}},
		"an older server":  {server: &signInServer{maySignIn: true, older: true}},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runAtTerminal(t, nil, detachedRun(tt.server.start(t), tt.args...)...)
			if err != nil || tt.server.created != 1 || strings.Contains(out, "is not signed in") {
				t.Fatalf("err = %v, created %d; want it created unasked\n%s", err, tt.server.created, out)
			}
			for _, query := range tt.server.asked {
				if strings.Contains(query, "sk-secret-value") {
					t.Errorf("the check sent a secret's value: %s", query)
				}
			}
		})
	}
}

// With nobody to ask, the create goes ahead and its warning is printed once.
func TestRunWithoutATerminalWarnsAndCreates(t *testing.T) {
	s := &signInServer{maySignIn: true}
	cmd := NewRootCommand()
	var out, errOut bytes.Buffer
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(detachedRun(s.start(t)))
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.created != 1 || len(s.asked) != 0 {
		t.Fatalf("created %d, asked %q; want it created with no check", s.created, s.asked)
	}
	if got := strings.Count(errOut.String(), signedOutWarning); got != 1 {
		t.Fatalf("the warning was said %d times, want once:\n%s", got, errOut.String())
	}
}

func TestImportWarningsAreEscaped(t *testing.T) {
	var out bytes.Buffer
	reportImportWarnings(&out, &sandboxImportResponse{Warnings: []string{"harness \x1b[31mred"}})
	if strings.Contains(out.String(), "\x1b") {
		t.Fatalf("an import's warning reached the terminal raw: %q", out.String())
	}
}

// The check reads no secret's value: a file may be a pipe, and what the check
// took from it the create would find missing.
func TestLaunchVariablesReadNoSecretFile(t *testing.T) {
	got, err := sandboxcreate.LaunchVariables(t.Context(), nil, "project-1", nil,
		[]string{"FROM_FILE=@/nonexistent/discobox-secret@api.example.com"}, nil)
	if err != nil || strings.Join(got, " ") != "FROM_FILE" {
		t.Fatalf("variables = %v, %v; want the name without the file read", got, err)
	}
}

// A secret typed where its variable's name belongs is refused before the
// check can send it to the server as a name.
func TestLaunchVariablesRefuseANameThisShellDoesNotHave(t *testing.T) {
	got, err := sandboxcreate.LaunchVariables(t.Context(), nil, "project-1", nil, []string{"sk-typed-as-a-name"}, nil)
	if err == nil || len(got) != 0 {
		t.Fatalf("variables = %v, %v; want it refused", got, err)
	}
}

func TestLaunchVariablesAreNames(t *testing.T) {
	t.Setenv("FROM_SHELL", "shell")
	_ = os.Unsetenv("NOT_SET_HERE")
	bindings, err := sandboxcreate.ParseBindings([]string{"github:GH_TOKEN"}, []string{"other"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := sandboxcreate.LaunchVariables(t.Context(), nil, "project-1",
		[]string{"PLAIN=x", "EMPTY=", "FROM_SHELL", "NOT_SET_HERE", "API_KEY=v"}, []string{"STORED=value"}, bindings)
	if err != nil {
		t.Fatal(err)
	}
	if want := "API_KEY FROM_SHELL GH_TOKEN PLAIN STORED"; strings.Join(got, " ") != want {
		t.Fatalf("variables = %v, want %s", got, want)
	}
}

// The console asks the server the run names about the harness and the
// variables the run names, and answers with that harness and its state.
func TestConsoleLaunchHarnessAsksAsTheRunIsGiven(t *testing.T) {
	fake := &signInServer{maySignIn: true}
	url := fake.start(t)
	client, err := (&App{serverURL: url}).apiClient()
	if err != nil {
		t.Fatal(err)
	}
	work := &apiDataSource{app: &App{serverURL: url}, client: client, projectID: "project-1"}
	ds := &apiDataSource{app: &App{}, projectID: "wrong-project", servers: []*tuiServer{{server: &server{name: "work-server"}, source: work}}}

	harness, err := ds.LaunchHarness(t.Context(), tui.RunRequest{Server: "work-server", Harness: " codex ", Env: []string{"SOME_VAR=private"}})
	if err != nil {
		t.Fatal(err)
	}
	if harness.ID != "hc_default" || !harness.SignIn.SignedOut() || !harness.SignIn.MaySignIn || harness.SignIn.Warning != signedOutWarning {
		t.Errorf("harness = %+v, want codex signed out, with the server's warning", harness)
	}
	harness, err = ds.LaunchHarness(t.Context(), tui.RunRequest{Server: "work-server", Harness: "codex", Secret: []string{"OPENAI_API_KEY=private"}})
	if err != nil || harness.SignIn.SignedOut() {
		t.Errorf("with its key among the run's secrets = %+v, %v; want signed in", harness, err)
	}
	if want := []string{"harness=codex&variable=SOME_VAR", "harness=codex&variable=OPENAI_API_KEY"}; !slices.Equal(fake.asked, want) {
		t.Errorf("asked = %q, want %q: names, never values", fake.asked, want)
	}
	if _, err := ds.LaunchHarness(t.Context(), tui.RunRequest{Server: "another"}); err == nil {
		t.Error("a server the window does not list was answered for")
	}
}
