package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

func TestParseRunOptions(t *testing.T) {
	opts, err := sandboxcreate.ParsePromptOptions(sandboxcreate.PromptOptions{Source: "https://example.com/repo.git@main"}, []string{"fix", "tests"})
	if err != nil {
		t.Fatalf("parseRunOptions: %v", err)
	}
	if opts.Source != "https://example.com/repo.git@main" {
		t.Fatalf("source = %q, want the repository with its ref", opts.Source)
	}
	if len(opts.Prompt) != 2 || opts.Prompt[0] != "fix" || opts.Prompt[1] != "tests" {
		t.Fatalf("prompt = %#v, want fix tests", opts.Prompt)
	}
}

func TestParseRunOptionsRejectsEmptySource(t *testing.T) {
	if _, err := sandboxcreate.ParsePromptOptions(sandboxcreate.PromptOptions{Source: " "}, []string{"fix"}); err == nil {
		t.Fatal("expected error for empty source")
	}
}

func TestRunCommandCreatesSandbox(t *testing.T) {
	serveSSHSync := preparePromptCreateSSHSync(t)
	t.Setenv("RUN_ENV_FROM_SHELL", "from-shell")
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	commit := strings.TrimSpace(git("rev-parse", "HEAD"))
	const sandboxID = "sbx_9qk5n25t2hh2rv00"
	var posted map[string]any
	var projectReads int
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/projects/project-1" {
			projectReads++
		}
		if serveSSHSync(w, r) {
			return
		}
		if projectReads != 1 {
			t.Errorf("read project %d times before creation, want one", projectReads)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/sandboxes" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"` + sandboxID + `","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "-d", "-e", "EXPLICIT=value", "-e", "RUN_ENV_FROM_SHELL", repo + "@HEAD", "fix", "tests"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute run: %v", err)
	}
	config := posted["config"].(map[string]any)
	nameParts := strings.Split(config["name"].(string), "_")
	if len(nameParts) != 2 || nameParts[0] == "" || nameParts[1] == "" {
		t.Fatalf("name = %q, want adjective_name", config["name"])
	}
	prompt, ok := config["prompt"].([]any)
	if !ok || len(prompt) != 2 || prompt[0] != "fix" || prompt[1] != "tests" {
		t.Fatalf("prompt = %#v, want [fix tests]", config["prompt"])
	}
	env, ok := config["env"].(map[string]any)
	if !ok {
		t.Fatalf("env = %#v, want object", config["env"])
	}
	if env["EXPLICIT"] != "value" || env["RUN_ENV_FROM_SHELL"] != "from-shell" {
		t.Fatalf("env = %#v, want explicit and shell values", env)
	}
	source, ok := config["source"].(map[string]any)
	if !ok {
		t.Fatalf("source = %#v, want object", config["source"])
	}
	if source["localDirectory"] != repo {
		t.Fatalf("localDirectory = %q, want %s", source["localDirectory"], repo)
	}
	checkout := source["checkout"].(map[string]any)
	if checkout["commit"] != commit || checkout["refType"] != "commit" {
		t.Fatalf("checkout = %#v, want commit %s", checkout, commit)
	}
	destination := source["destination"].(map[string]any)
	// Where a source from this test's directory lands in the sandbox; see
	// wantSourceDirectory.
	wantDir := wantSourceDirectory(t, repo)
	if destination["directory"] != wantDir || destination["workingDirectory"] != wantDir {
		t.Fatalf("destination = %#v, want %s", destination, wantDir)
	}
	workspace := source["workspace"].(map[string]any)
	if workspace["mode"] != "clean" {
		t.Fatalf("workspace = %#v, want clean", workspace)
	}
	if output := out.String(); !strings.Contains(output, sandboxID) {
		t.Fatalf("output = %q, want sandbox ID", output)
	}
	managedConfig := filepath.Join(cliStateDir(), "ssh", sshConfigNamespace(server.URL, "project-1"), "config")
	configBytes, err := os.ReadFile(managedConfig)
	if err != nil {
		t.Fatalf("read automatically synchronized SSH config: %v", err)
	}
	if config := string(configBytes); !strings.Contains(config, "Host "+sandboxID+" ") || !strings.Contains(config, "User "+sandboxID) || strings.Contains(config, "run-test") {
		t.Fatalf("automatically synchronized SSH config does not contain the created sandbox:\n%s", config)
	}
}

// "." is this directory, the SOURCE nearly every run gives.
func TestRunCommandTakesDotForTheCurrentDirectory(t *testing.T) {
	serveSSHSync := preparePromptCreateSSHSync(t)
	repo := newRunSourceTestRepo(t)
	t.Chdir(repo)
	var posted map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if serveSSHSync(w, r) {
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/sandboxes" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"sbx_9qk5n25t2hh2rv00","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "-d", ".", "fix", "tests"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute run: %v", err)
	}
	config := posted["config"].(map[string]any)
	source, ok := config["source"].(map[string]any)
	if !ok {
		t.Fatalf("source = %#v, want object", config["source"])
	}
	if source["localDirectory"] != repo {
		t.Fatalf("localDirectory = %q, want %s", source["localDirectory"], repo)
	}
	destination := source["destination"].(map[string]any)
	// Where a source from this test's directory lands in the sandbox; see
	// wantSourceDirectory.
	wantDir := wantSourceDirectory(t, repo)
	if destination["directory"] != wantDir || destination["workingDirectory"] != wantDir {
		t.Fatalf("destination = %#v, want %s", destination, wantDir)
	}
	prompt, ok := config["prompt"].([]any)
	if !ok || len(prompt) != 2 || prompt[0] != "fix" || prompt[1] != "tests" {
		t.Fatalf("prompt = %#v, want [fix tests]", config["prompt"])
	}
}

func TestRunCommandStillAcceptsDashDashSeparator(t *testing.T) {
	serveSSHSync := preparePromptCreateSSHSync(t)
	repo := newRunSourceTestRepo(t)
	var sawCreate bool
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if serveSSHSync(w, r) {
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/sandboxes" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		sawCreate = true
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"sbx_9qk5n25t2hh2rv00","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "-d", repo + "@HEAD", "--", "hello", "--flag-like", "prompt"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute run: %v", err)
	}
	if !sawCreate {
		t.Fatal("expected sandbox create request")
	}
}

func TestCreateRunSandboxBodyUsesSplitSourceRef(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	commit := strings.TrimSpace(git("rev-parse", "HEAD"))

	body, local, err := sandboxcreate.BuildPromptSandboxBody(t.Context(), sandboxcreate.PromptOptions{
		Source: repo + "@HEAD",
		Prompt: []string{"hello", "world"},
		Env:    []string{"RUN_BODY_ENV=value"},
	})
	if err != nil {
		t.Fatalf("createRunSandboxBody: %v", err)
	}
	defer local.Close()
	if len(body.Config.Value.Prompt) != 2 || body.Config.Value.Prompt[0] != "hello" || body.Config.Value.Prompt[1] != "world" {
		t.Fatalf("prompt = %#v, want [hello world]", body.Config.Value.Prompt)
	}
	env, ok := body.Config.Value.Env.Get()
	if !ok || env["RUN_BODY_ENV"] != "value" {
		t.Fatalf("env = %#v ok=%t, want RUN_BODY_ENV", env, ok)
	}
	source, ok := body.Config.Value.Source.Get()
	if !ok {
		t.Fatal("expected source")
	}
	if source.LocalDirectory.Value != filepath.Clean(repo) {
		t.Fatalf("localDirectory = %q, want %s", source.LocalDirectory.Value, repo)
	}
	checkout, ok := source.Checkout.Get()
	if !ok || checkout.Commit.Value != commit || checkout.RefType.Value != "commit" {
		t.Fatalf("checkout = %#v ok=%t, want commit %s", checkout, ok, commit)
	}
}

func TestCreateRunSandboxBodySecrets(t *testing.T) {
	repo := newRunSourceTestRepo(t)

	body, local, err := sandboxcreate.BuildPromptSandboxBody(t.Context(), sandboxcreate.PromptOptions{
		Source: repo,
		Env:    []string{"PLAIN=value"},
		Secret: []string{"OPENAI_API_KEY=sk-secret", "GITHUB_TOKEN=ghp_x@api.github.com"},
	})
	if err != nil {
		t.Fatalf("createRunSandboxBody: %v", err)
	}
	defer local.Close()
	env, ok := body.Config.Value.Env.Get()
	if !ok || env["PLAIN"] != "value" {
		t.Fatalf("env = %#v ok=%t, want PLAIN", env, ok)
	}
	if len(body.Config.Value.Secrets) != 2 {
		t.Fatalf("secrets = %#v, want 2 entries", body.Config.Value.Secrets)
	}
	byEnv := map[string]apimodel.SandboxSecretInput{}
	for _, s := range body.Config.Value.Secrets {
		byEnv[s.Env] = s
	}
	if got := byEnv["OPENAI_API_KEY"]; got.Value != "sk-secret" || got.Host.Set {
		t.Fatalf("OPENAI_API_KEY = %#v, want inline value sent anywhere", got)
	}
	if got := byEnv["GITHUB_TOKEN"]; got.Value != "ghp_x" || got.Host.Or("") != "api.github.com" {
		t.Fatalf("GITHUB_TOKEN = %#v, want inline value sent to its host", got)
	}
}

// run must attach the sandbox-agent's virtual primary id, not the concrete id
// it polled for: attaching a concrete id addresses one session, so a primary
// that ended before or during the attach would fail instead of being relaunched.
//
// It goes there as a stream when there is no window to draw — the buffers a
// test hands it are no terminal — and when --raw asks for that stream on a
// terminal that could have drawn one.
func TestRunCommandAttachesVirtualPrimaryTerminal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{name: "with nothing to draw a window on"},
		{name: "with --raw", flags: []string{"--raw"}},
	} {
		t.Run(tc.name, func(t *testing.T) { runAttachesVirtualPrimaryTerminal(t, tc.flags) })
	}
}

func runAttachesVirtualPrimaryTerminal(t *testing.T, flags []string) {
	serveSSHSync := preparePromptCreateSSHSync(t)
	repo := newRunSourceTestRepo(t)
	const sandboxID = "sbx_9qk5n25t2hh2rv00"
	var attachPath string
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if serveSSHSync(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/sandboxes":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(runTestSandboxJSON(sandboxID, "pending")))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/sandboxes/"+sandboxID:
			_, _ = w.Write([]byte(runTestSandboxJSON(sandboxID, "running")))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/sandboxes/"+sandboxID+"/agent/execs":
			_, _ = w.Write([]byte(`{"execs":[{"id":"ex_primaryterminal000","harnessId":"codex","primary":true,"status":"running","command":["codex"],"workdir":"/workspace","tty":true,"createdAt":"2026-01-01T00:00:00Z"}]}`))
		case strings.HasSuffix(r.URL.Path, "/attach"):
			attachPath = r.URL.Path
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"session is no longer available to attach"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetOut(&bytes.Buffer{})
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	args := []string{"--server", server.URL, "--project", "project-1", "run", repo + "@HEAD"}
	args = append(args, flags...)
	cmd.SetArgs(append(args, "fix", "tests"))

	err := cmd.Execute()
	t.Logf("run err = %v", err)
	if err == nil {
		t.Fatal("execute run error = nil, want the rejected attach")
	}
	if want := "/projects/project-1/sandboxes/" + sandboxID + "/agent/execs/primary/attach"; attachPath != want {
		t.Fatalf("attach path = %q, want %q", attachPath, want)
	}
	// The attach is over, so the discobox it was on is named last, where
	// somebody back at their shell will see it.
	if want := "Created discobox " + sandboxID + " (run-test)\n"; !strings.HasSuffix(stderr.String(), want) {
		t.Fatalf("stderr = %q, want it to end with %q", stderr.String(), want)
	}
}

// runTestSandboxJSON builds a sandbox response in the phase the caller names,
// filling in both state axes the way the server would (ADR 0034) plus the
// derived displayState the CLI actually waits on — a fixture that omitted it
// would leave the wait loop spinning forever.
//
// The phases that are not existence states are runtime ones, and a sandbox with
// a runtime state has necessarily converged, so they come back as `ready` plus
// the observation.
func runTestSandboxJSON(sandboxID, phase string) string {
	state, runtimeState, displayState := phase, "", phase
	switch phase {
	case "pending", "awaiting_source":
		displayState = "starting"
	case "failed":
		displayState = "error"
	default:
		state, runtimeState = "ready", phase
	}
	runtime := `"state":"` + state + `","displayState":"` + displayState + `","desiredState":"present","generation":1,"observedGeneration":1`
	if runtimeState != "" {
		runtime += `,"runtimeState":"` + runtimeState + `"`
	}
	return `{"id":"` + sandboxID + `","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"runtime":{` + runtime + `},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`
}

// wantSourceDirectory is where the source these tests create lands inside the
// sandbox.
//
// Their repositories are built under t.TempDir(), which is /tmp — a directory
// the sandbox's own systemd owns, so a source is never placed there and is
// clamped to the default location instead (ADR 26-09-09-044 on source host paths). What
// each of these tests is about is the request the create sends, not the
// mirroring rule, which is asserted where it lives, in internal/sandboxcreate.
func wantSourceDirectory(t *testing.T, repoRoot string) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		// /tmp is deliberately absent from sandboxcreate's mirrorable roots, so
		// a source there has no host path to keep and lands at the default.
		// Resolved rather than compared literally: macOS reports /tmp as
		// /private/tmp, and newRunSourceTestRepo canonicalizes what it returns.
		tmp, err := filepath.EvalSymlinks("/tmp")
		if err != nil {
			t.Fatalf("resolve /tmp: %v", err)
		}
		if !strings.HasPrefix(filepath.ToSlash(repoRoot), filepath.ToSlash(tmp)+"/") {
			t.Fatalf("test repo %s is not under %s; this expectation assumes a source that cannot be mirrored", repoRoot, tmp)
		}
		return "/workspace/source"
	}
	volume := filepath.VolumeName(repoRoot)
	if len(volume) != 2 || volume[1] != ':' {
		t.Fatalf("test repo %s has no drive letter to mount", repoRoot)
	}
	return path.Clean("/mnt/" + strings.ToLower(volume[:1]) + filepath.ToSlash(repoRoot[len(volume):]))
}

// The window is handed the whole command: every flag that describes the create,
// in the shape the launcher's own Enter produces. What is not there is what a
// window means — -d never reaches one, and --raw is the choice not to open one.
func TestRunWindowRequestCarriesTheCommand(t *testing.T) {
	app := &App{}
	opts := runCommandOptions{declaredSources: false, source: "../foo@HEAD"}
	opts.prompt.Harness = "codex"
	opts.prompt.Env = []string{"MODE=test"}
	opts.prompt.Secret = []string{"OPENAI_API_KEY=sk-x"}
	opts.prompt.Include = []string{"../bar"}
	opts.bind = []string{"github:GH_TOKEN@github.com"}
	opts.delegate = []string{"npm"}
	opts.egress = &apimodel.EgressPolicy{
		Allow:         apiclientgen.NewOptNilStringArray([]string{"github.com"}),
		DenyByDefault: apiclientgen.NewOptBool(true),
	}

	req := app.runWindowRequest(&opts, []string{"fix", "the", "tests"})

	if !slices.Equal(req.Prompt, []string{"fix", "the", "tests"}) {
		t.Fatalf("prompt = %q, want the words the shell split", req.Prompt)
	}
	if req.Source != "../foo@HEAD" {
		t.Fatalf("source = %q, want SOURCE as it was given, ref and all", req.Source)
	}
	if req.Harness != "codex" || !slices.Equal(req.Env, []string{"MODE=test"}) ||
		!slices.Equal(req.Secret, []string{"OPENAI_API_KEY=sk-x"}) || !slices.Equal(req.Include, []string{"../bar"}) ||
		!slices.Equal(req.Bind, []string{"github:GH_TOKEN@github.com"}) || !slices.Equal(req.Delegate, []string{"npm"}) {
		t.Fatalf("request = %+v, want every flag that describes the create", req)
	}
	if !req.SkipDeclaredSources {
		t.Fatal("--declared-sources=false should reach the window")
	}
	if req.Egress == nil || !req.Egress.DenyByDefault || !slices.Equal(req.Egress.Allow, []string{"github.com"}) || req.Egress.Passthrough != nil {
		t.Fatalf("egress = %+v, want the discobox's own level", req.Egress)
	}
	if back := egressLevel(*req.Egress); back.Passthrough.Set {
		t.Fatalf("egress back = %+v, want no passthrough sent when none was given", back)
	}
}

// --include-dirty is an answer the window does not ask again, either way: the
// work goes in only when the flag says so. What the window still asks is the
// copy question, which the request leaves open.
func TestRunWindowRequestAnswersIncludeDirty(t *testing.T) {
	app := &App{}
	for _, tc := range []struct {
		flag bool
		want string
	}{
		{flag: false, want: "false"},
		{flag: true, want: "true"},
	} {
		opts := runCommandOptions{includeDirty: tc.flag}
		req := app.runWindowRequest(&opts, nil)
		if req.IncludeDirty != tc.want || req.CopyDirectory != "" {
			t.Fatalf("--include-dirty=%v reached the window as %q (copy %q), want %q and the copy left to ask", tc.flag, req.IncludeDirty, req.CopyDirectory, tc.want)
		}
	}
}

// Every spelling of run makes a discobox: `new` was the command's name for a
// while and scripts say it, and `create` is what someone reaching for "make a
// discobox" types. The tests that drive a create say run; this keeps the
// aliases from being lost unnoticed.
func TestEveryAliasOfRunCreatesADiscobox(t *testing.T) {
	for _, name := range []string{"new", "create"} {
		t.Run(name, func(t *testing.T) { testAliasCreatesADiscobox(t, name) })
	}
}

func testAliasCreatesADiscobox(t *testing.T, name string) {
	serveSSHSync := preparePromptCreateSSHSync(t)
	repo := newRunSourceTestRepo(t)
	t.Chdir(repo)
	var posted map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if serveSSHSync(w, r) {
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/sandboxes" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"sbx_9qk5n25t2hh2rv00","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", name, "-d", ".", "fix", "tests"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute %s: %v", name, err)
	}
	if posted == nil {
		t.Fatalf("%s posted no create", name)
	}
	// The same prompt run would send: one command, several spellings.
	config := posted["config"].(map[string]any)
	prompt, ok := config["prompt"].([]any)
	if !ok || len(prompt) != 2 || prompt[0] != "fix" || prompt[1] != "tests" {
		t.Fatalf("prompt = %#v, want the words after the command", config["prompt"])
	}
}

func TestRunHelpExplainsWhenDetachedDirectoryCopyPrompts(t *testing.T) {
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"run", "--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute run help: %v", err)
	}

	help := strings.Join(strings.Fields(out.String()), " ")
	if !strings.Contains(help, "stdin, stdout, and stderr") {
		t.Fatal("run help omits that detached directory copy prompts require terminal stdin, stdout, and stderr")
	}
}
