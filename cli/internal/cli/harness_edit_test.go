package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adrg/xdg"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

func editTestConfig() *apimodel.HarnessConfig {
	return &apimodel.HarnessConfig{
		ID:       "hc_1",
		Revision: apiclientgen.NewOptInt64(7),
		Name:     "Claude",
		Files: apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{
			{Path: "settings.json", Content: "declared"},
		}),
		ConfiguredFiles: apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{
			{Path: ".claude.json", Content: "configured", CreateOnly: apiclientgen.NewOptBool(true)},
			{Path: "settings.json", Content: "configured overlay"},
		}),
	}
}

// Each path is listed once, as a sandbox is given it: a person's override
// over the configured overlay over the bundle's file.
func TestFindHarnessFileIsTheEffectiveFile(t *testing.T) {
	cfg := editTestConfig()
	file, ok := findHarnessFile(cfg, "settings.json")
	if !ok || file.Source != tui.HarnessFileSaved || file.Content != "configured overlay" ||
		len(file.Shadows) != 1 || file.Shadows[0] != tui.HarnessFileFromBundle {
		t.Fatalf("findHarnessFile(settings.json) = %+v, %v; want the configured overlay over the bundle's", file, ok)
	}
	if _, ok := findHarnessFile(cfg, "missing"); ok {
		t.Fatal("findHarnessFile should miss unknown paths")
	}
	cfg.FileOverrides = apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{{Path: "settings.json", Content: "mine"}})
	file, _ = findHarnessFile(cfg, "settings.json")
	if file.Source != tui.HarnessFileOverride || file.Content != "mine" ||
		len(file.Shadows) != 2 || file.Shadows[0] != tui.HarnessFileSaved {
		t.Fatalf("findHarnessFile(settings.json) = %+v; want the override over both", file)
	}
	if n := len(harnessEffectiveFiles(cfg)); n != 2 {
		t.Fatalf("effective files = %d, want each path once", n)
	}
}

// fakeEditor writes a shell script that appends to the file it is given and
// points $EDITOR at it, standing in for an interactive editor.
// fakeEditorEnv makes the test binary act as $EDITOR instead of running tests.
// Its value is written to the file being edited; empty leaves the file alone.
const fakeEditorEnv = "DISCOBOX_TEST_FAKE_EDITOR"

// TestMain lets the test binary stand in for the user's editor.
//
// The obvious stand-in is a shell script, but Windows cannot exec one, and the
// CLI runs the editor directly rather than through a shell
// (harness_edit.go's exec.CommandContext), so re-executing this binary is both
// portable and a faithful reproduction of how a real editor is launched.
func TestMain(m *testing.M) {
	if want, editing := os.LookupEnv(fakeEditorEnv); editing {
		if want != "" && len(os.Args) > 1 {
			if err := os.WriteFile(os.Args[1], []byte(want), 0o600); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		os.Exit(0)
	}
	// A developer's machine is as often a WSL distribution as a plain Linux
	// one, and there every command that writes an ssh_config takes the WSL
	// bridge: it shells out to the real cmd.exe and writes into the real
	// Windows profile, which is neither what those tests mean nor something a
	// test may touch. The fake machine in tools_vscode_wsl_test.go sets these
	// back for the tests that are about the bridge.
	for _, name := range []string{"WSL_DISTRO_NAME", "WSL_INTEROP"} {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	// Every listing reads the registered servers, and a developer's own would
	// otherwise be asked about by every test that lists anything. A test that
	// is about them registers its own (useTempServersFile).
	config, err := os.MkdirTemp("", "discobox-cli-config-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.Setenv("XDG_CONFIG_HOME", config); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	xdg.Reload()
	// And the client's own configuration file, which a developer may point
	// anywhere: a test about client.yaml writes and names its own.
	if err := os.Unsetenv("DISCOBOX_CLIENT_CONFIG_FILE"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(config)
	if code == 0 && !followersStopped() {
		code = 1
	}
	os.Exit(code)
}

// followersStopped reports whether every console event follower a test
// started has stopped. One that outlives its test redials its server's event
// stream for the rest of the run, and once that server's port is handed to a
// later test's fake server, that fake gets a request it never expected and
// fails a test that has nothing to do with it (#2374). A test that makes a
// data source with newAPIDataSource gives it t.Context().
func followersStopped() bool {
	const name = "(*sandboxFollow).run"
	deadline := time.Now().Add(5 * time.Second)
	for {
		buf := make([]byte, 1<<24)
		stacks := string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, name) {
			return true
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(os.Stderr, "an event follower outlived its test: give newAPIDataSource the test's context (t.Context())\n\n%s\n", stacks)
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// fakeEditor points $EDITOR at this test binary. write is the content the
// "editor" leaves in the file; empty means it exits without touching it.
func fakeEditor(t *testing.T, write string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", exe)
	t.Setenv(fakeEditorEnv, write)
}

func TestEditHarnessFileUpdatesConfiguredBucket(t *testing.T) {
	fakeEditor(t, "edited")

	var gotBody map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects/project-1/harness-configs/hc_1" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode update body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"hc_1","projectId":"project-1","slug":"claude","name":"Claude","runCommand":["claude"],"builtIn":false,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(server.Close)
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	a := &App{}
	changed, err := a.editHarnessFile(context.Background(), client, "project-1", editTestConfig(), ".claude.json", false, nil, os.Stdout, os.Stderr)
	if err != nil {
		t.Fatalf("editHarnessFile: %v", err)
	}
	if !changed {
		t.Fatal("editHarnessFile should report the change")
	}

	if gotBody["revision"] != float64(7) {
		t.Fatalf("lost original editor revision: %v", gotBody["revision"])
	}
	if _, ok := gotBody["fileOverrides"]; ok {
		t.Fatalf("editing a configured file must not touch a person's files: %v", gotBody)
	}
	files, ok := gotBody["configuredFiles"].([]any)
	if !ok || len(files) != 2 {
		t.Fatalf("configuredFiles = %v, want the full 2-entry set", gotBody["configuredFiles"])
	}
	edited := files[0].(map[string]any)
	if edited["path"] != ".claude.json" || edited["content"] != "edited" {
		t.Fatalf("edited entry = %v, want .claude.json with new content", edited)
	}
	if edited["createOnly"] != true {
		t.Fatalf("edited entry lost its createOnly flag: %v", edited)
	}
	if other := files[1].(map[string]any); other["content"] != "configured overlay" {
		t.Fatalf("sibling file content changed: %v", other)
	}
}

// A bundle's file is re-read whenever the bundle moves, so an edit to it is
// saved as the person's override, beside the overrides they already have.
func TestEditHarnessFileSavesABundleFileAsAnOverride(t *testing.T) {
	fakeEditor(t, "edited")

	var gotBody map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode update body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"hc_1","projectId":"project-1","slug":"claude","name":"Claude","runCommand":["claude"],"builtIn":true,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(server.Close)
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	cfg := editTestConfig()
	cfg.Files = apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{
		{Path: "bundle.json", Content: "bundle", CreateOnly: apiclientgen.NewOptBool(true)},
	})
	cfg.FileOverrides = apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{{Path: "mine.txt", Content: "mine"}})

	if _, err := (&App{}).editHarnessFile(context.Background(), client, "project-1", cfg, "bundle.json", false, nil, os.Stdout, os.Stderr); err != nil {
		t.Fatalf("editHarnessFile: %v", err)
	}
	for _, key := range []string{"files", "configuredFiles"} {
		if _, ok := gotBody[key]; ok {
			t.Fatalf("editing a bundle file sent %s: %v", key, gotBody)
		}
	}
	files, ok := gotBody["fileOverrides"].([]any)
	if !ok || len(files) != 2 {
		t.Fatalf("fileOverrides = %v, want the person's file and the edited one", gotBody["fileOverrides"])
	}
	edited := files[1].(map[string]any)
	if edited["path"] != "bundle.json" || edited["content"] != "edited" || edited["createOnly"] != true {
		t.Fatalf("edited entry = %v, want bundle.json as an override, still create-only", edited)
	}
}

func TestEditHarnessFileNoChangeSkipsUpdate(t *testing.T) {
	fakeEditor(t, "")

	server := httptest.NewServer(ignoringPortProbe(func(_ http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected request %s %s; unchanged edits must not call the API", r.Method, r.URL.Path)
	}))
	t.Cleanup(server.Close)
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	a := &App{}
	changed, err := a.editHarnessFile(context.Background(), client, "project-1", editTestConfig(), "settings.json", false, nil, os.Stdout, os.Stderr)
	if err != nil {
		t.Fatalf("editHarnessFile: %v", err)
	}
	if changed {
		t.Fatal("editHarnessFile should report no change")
	}
}

func TestEditHarnessFileUnknownPathListsFiles(t *testing.T) {
	a := &App{}
	_, err := a.editHarnessFile(context.Background(), nil, "project-1", editTestConfig(), "nope", false, nil, os.Stdout, os.Stderr)
	if err == nil {
		t.Fatal("expected an error for an unknown path")
	}
	for _, want := range []string{".claude.json", "settings.json"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should list available file %q", err, want)
		}
	}
}

func TestEditorSaveUsesOriginalRevisionAndReportsConflict(t *testing.T) {
	fakeEditor(t, "edited")
	// The editor was opened on revision7; another save has committed revision8.
	cfg := editTestConfig()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut && r.Method != http.MethodPatch {
			t.Fatalf("editor re-read newer config: %s", r.Method)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["revision"] != float64(7) {
			t.Fatalf("edited revision was replaced: %v", body["revision"])
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"status":409,"title":"Conflict","detail":"harness configuration changed"}`))
	}))
	defer server.Close()
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := (&App{}).editHarnessFile(t.Context(), client, "project-1", cfg, ".claude.json", false, nil, os.Stdout, os.Stderr)
	if changed || err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("stale editor save: changed=%v err=%v", changed, err)
	}
}

func envTestConfig() *apimodel.HarnessConfig {
	cfg := editTestConfig()
	cfg.Slug = "claude"
	cfg.EnvOverrides = apiclientgen.NewOptNilHarnessConfigEnvOverrides(apiclientgen.HarnessConfigEnvOverrides{"A": "1", "API_TOKEN": "x"})
	return cfg
}

// A value stored forced plain is shown forced plain, so saving the text
// unchanged but for another line keeps it.
func TestHarnessEnvTextMarksAForcedPlainName(t *testing.T) {
	text := harnessEnvText(envTestConfig())
	if !strings.Contains(text, "\nA=1\nAPI_TOKEN!=x\n") {
		t.Fatalf("text = %q", text)
	}
}

func TestEditHarnessEnvSavesTheWholeEnvironment(t *testing.T) {
	fakeEditor(t, "# a comment\nA=2\nAPI_TOKEN!=x\n\nB=b=c\r\n")
	var gotBody map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		// The generated client sends the route under /api once the server
		// serves it there; the CLI's own client sends the older path.
		if r.Method != http.MethodPatch && r.Method != http.MethodPut || strings.TrimPrefix(r.URL.Path, "/api") != "/projects/project-1/harness-configs/hc_1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode update body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"hc_1","projectId":"project-1","slug":"claude","name":"Claude","runCommand":["claude"],"builtIn":false,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(server.Close)
	client, err := apiclientgen.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := editHarnessEnv(t.Context(), client, "project-1", envTestConfig(), nil, os.Stdout, os.Stderr)
	if err != nil || !changed {
		t.Fatalf("editHarnessEnv = %v, %v", changed, err)
	}
	env, err := json.Marshal(gotBody["envOverrides"])
	if err != nil {
		t.Fatal(err)
	}
	if string(env) != `{"A":"2","API_TOKEN":"x","B":"b=c"}` || gotBody["revision"] != float64(7) {
		t.Fatalf("body = %v", gotBody)
	}
}

func TestEditHarnessEnvRefusesACredentialName(t *testing.T) {
	for _, text := range []string{"A=1\nSECRET_KEY=v\n", "A=1\nA=2\n", "A=1\nnot a line\n"} {
		fakeEditor(t, text)
		client, err := apiclientgen.NewClient("http://127.0.0.1:1")
		if err != nil {
			t.Fatal(err)
		}
		changed, err := editHarnessEnv(t.Context(), client, "project-1", envTestConfig(), nil, os.Stdout, os.Stderr)
		if err == nil || changed || !strings.Contains(err.Error(), "nothing was saved") {
			t.Fatalf("%q: editHarnessEnv = %v, %v, want it refused", text, changed, err)
		}
	}
}

// A new file is the person's own, added beside their others.
func TestEditHarnessFileCreatesAPersonsFile(t *testing.T) {
	fakeEditor(t, "model = \"x\"\n")
	var gotBody map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode update body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"hc_1","projectId":"project-1","slug":"claude","name":"Claude","runCommand":["claude"],"builtIn":false,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(server.Close)
	client, err := apiclientgen.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := (&App{}).editHarnessFile(t.Context(), client, "project-1", editTestConfig(), ".codex/config.toml", true, nil, os.Stdout, os.Stderr)
	if err != nil || !changed {
		t.Fatalf("editHarnessFile = %v, %v", changed, err)
	}
	files, _ := gotBody["fileOverrides"].([]any)
	if len(files) != 1 || files[0].(map[string]any)["path"] != ".codex/config.toml" || files[0].(map[string]any)["content"] != "model = \"x\"\n" {
		t.Fatalf("fileOverrides = %v", gotBody["fileOverrides"])
	}
	if _, ok := gotBody["configuredFiles"]; ok {
		t.Fatalf("a new file touched the saved files: %v", gotBody)
	}
}
