package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-faster/jx"
	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/keys"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/pkg/version"
)

func TestWriteProviderTableIncludesConfigAndSetSecretFields(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	provider := &apimodel.SandboxProviderInstance{
		ID:       "provider-1",
		Name:     "VM",
		Type:     "vm",
		Config:   jx.Raw(`{"driver": "boxd", "deliverProviderKey": true}`),
		Disabled: true,
	}
	provider.SecretFields.SetTo([]string{"apiKey"})
	if err := app.writeProvider(cmd, provider); err != nil {
		t.Fatalf("writeProvider: %v", err)
	}

	output := out.String()
	for _, want := range []string{
		"FIELD",
		"CONFIG",
		`{"driver":"boxd","deliverProviderKey":true}`,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("provider output = %q, want %q", output, want)
		}
	}
	if !regexp.MustCompile(`(?m)^apiKey +\(set\)$`).MatchString(output) {
		t.Fatalf("provider output = %q, want a row apiKey (set)", output)
	}
}

// A provider says what changes it, and the server configuration file's
// conflict when it has one; an older server's, which says nothing, is the
// API's.
func TestWriteProviderSaysWhatManagesIt(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	provider := &apimodel.SandboxProviderInstance{ID: "provider-1", Name: "boxd", Type: "boxd"}
	provider.ManagedBy.SetTo(apiclientgen.SandboxProviderInstanceManagedByConfig)
	provider.ConfigConflict.SetTo("the provider has pools, so driver.region cannot change")
	if err := app.writeProvider(cmd, provider); err != nil {
		t.Fatalf("writeProvider: %v", err)
	}
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`(?m)^MANAGED BY +config$`),
		regexp.MustCompile(`(?m)^CONFIG CONFLICT +the provider has pools, so driver.region cannot change$`),
	} {
		if !want.MatchString(out.String()) {
			t.Fatalf("provider output = %q, want %s", out.String(), want)
		}
	}

	out.Reset()
	if err := app.writeProviders(cmd, []apimodel.SandboxProviderInstance{{ID: "provider-2", Name: "old", Type: "docker"}}); err != nil {
		t.Fatalf("writeProviders: %v", err)
	}
	if !regexp.MustCompile(`(?m)^ID +NAME +TYPE +DISABLED +MANAGED BY +UPDATED$`).MatchString(out.String()) || !regexp.MustCompile(`(?m)^provider-2 +old +docker +false +api `).MatchString(out.String()) {
		t.Fatalf("providers output = %q, want a MANAGED BY column reading api", out.String())
	}
}

func TestWritePoolTableIncludesRuntimeState(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	err := app.writePool(cmd, &apimodel.Pool{
		ID:                 "pool-1",
		ProviderInstanceId: "provider-1",
		State:              "failed",
		ErrorMessage:       apiclientgen.NewOptString("docker create failed"),
		Name:               "Default",
	})
	if err != nil {
		t.Fatalf("writePool: %v", err)
	}

	output := out.String()
	for _, want := range []string{
		"STATE",
		"failed",
		"MESSAGE",
		"docker create failed",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("pool output = %q, want %q", output, want)
		}
	}
}

func TestWritePoolsTableIncludesStateAndMessage(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	err := app.writePools(cmd, []apimodel.Pool{{
		ID:                 "pool-1",
		Name:               "Default",
		ProviderInstanceId: "provider-1",
		State:              "registering",
		ErrorMessage:       apiclientgen.NewOptString("pool agent did not register before timeout"),
	}})
	if err != nil {
		t.Fatalf("writePools: %v", err)
	}

	output := out.String()
	for _, want := range []string{"STATE", "registering", "pool agent did not register before timeout"} {
		if !strings.Contains(output, want) {
			t.Fatalf("pools output = %q, want %q", output, want)
		}
	}
}

// A pool's name and message are written by people and agents, so the table
// prints an escape sequence in them as text rather than sending it to the
// terminal.
func TestWritePoolsTableEscapesNamesAndMessages(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	err := app.writePools(cmd, []apimodel.Pool{{
		ID:                 "pool-1",
		Name:               "evil\x1b]0;owned\x07",
		ProviderInstanceId: "provider-1",
		State:              "failed",
		ErrorMessage:       apiclientgen.NewOptString("boom\x1b[2J\noutput:\nrm: denied"),
	}})
	if err != nil {
		t.Fatalf("writePools: %v", err)
	}
	output := out.String()
	if strings.ContainsRune(output, 0x1b) || strings.ContainsRune(output, 0x07) {
		t.Fatalf("pools output carries a raw control character: %q", output)
	}
	for _, want := range []string{`evil\x1b]0;owned\a`, `boom\x1b[2J output: rm: denied`} {
		if !strings.Contains(output, want) {
			t.Fatalf("pools output = %q, want %q printed inert", output, want)
		}
	}
}

func TestQuietListWritersPrintFullIDsOnly(t *testing.T) {
	app := &App{output: "table", quiet: true}
	tests := []struct {
		name  string
		write func(*cobra.Command) error
		want  string
	}{
		{
			name: "sandboxes",
			write: func(cmd *cobra.Command) error {
				return app.writeSandboxes(cmd, []apimodel.Sandbox{{ID: "sandbox-full-id"}}, nil, false)
			},
			want: "sandbox-full-id\n",
		},
		{
			name: "provider catalog",
			write: func(cmd *cobra.Command) error {
				return app.writeProviderCatalog(cmd, []apimodel.SandboxProviderCatalogItem{{ID: "docker"}})
			},
			want: "docker\n",
		},
		{
			name: "providers",
			write: func(cmd *cobra.Command) error {
				return app.writeProviders(cmd, []apimodel.SandboxProviderInstance{{ID: "provider-full-id"}})
			},
			want: "provider-full-id\n",
		},
		{
			name: "pools",
			write: func(cmd *cobra.Command) error {
				return app.writePools(cmd, []apimodel.Pool{{ID: "pool-full-id"}})
			},
			want: "pool-full-id\n",
		},
		{
			name: "harnesses",
			write: func(cmd *cobra.Command) error {
				return app.writeHarnesses(cmd, []apimodel.HarnessConfig{{ID: "harness-full-id"}}, "", nil)
			},
			want: "harness-full-id\n",
		},
		{
			name: "jobs",
			write: func(cmd *cobra.Command) error {
				return app.writeJobs(cmd, []apimodel.Job{{ID: "job-full-id"}})
			},
			want: "job-full-id\n",
		},
		{
			// What a harness's variables are: the env names, declared ones
			// first.
			name: "harness secret bindings",
			write: func(cmd *cobra.Command) error {
				return app.writeHarnessSecretBindings(cmd,
					[]apimodel.HarnessConfigSecret{{Name: "ANTHROPIC_API_KEY"}},
					[]apimodel.SecretBinding{{EnvVar: apiclientgen.NewOptString("ANTHROPIC_API_KEY"), SecretId: "sec_1", Use: true}, {EnvVar: apiclientgen.NewOptString("EXTRA"), SecretId: "sec_2", Use: true}})
			},
			want: "ANTHROPIC_API_KEY\nEXTRA\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			var out bytes.Buffer
			cmd.SetOut(&out)
			if err := tt.write(cmd); err != nil {
				t.Fatalf("write quiet output: %v", err)
			}
			if got := out.String(); got != tt.want {
				t.Fatalf("quiet output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRootCommandHelp(t *testing.T) {
	cmd := NewRootCommand()
	if cmd.Name() != "discobox" {
		t.Fatalf("root command name = %q, want discobox", cmd.Name())
	}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--help"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute help: %v", err)
	}
	listed := func(name string) bool {
		return bytes.Contains(out.Bytes(), []byte("\n  "+name+" ")) || bytes.Contains(out.Bytes(), []byte("\n  "+name+", "))
	}
	if !listed("run") {
		t.Fatalf("help output = %q, want visible run command", out.String())
	}
	// The same for the console's earlier name.
	if !listed("console") {
		t.Fatalf("help output = %q, want visible console command", out.String())
	}
	tui, _, err := cmd.Find([]string{"tui"})
	if err != nil || tui.Name() != "tui" {
		t.Fatalf("find the console's old name: command=%v err=%v", tui, err)
	}
	if !tui.Hidden {
		t.Fatal("tui is listed in the command list")
	}
	if listed("tui") {
		t.Fatalf("help output = %q, want tui unlisted", out.String())
	}
	if !listed("admin") {
		t.Fatalf("help output = %q, want visible admin command", out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("Manage advanced Discobox configuration")) {
		t.Fatalf("help output = %q, want admin command description", out.String())
	}
	// exec is the exception among the admin children: the friendly root `exec`
	// runs a command in a sandbox, while `admin exec` keeps the raw subcommands.
	// It was `shell`, which still runs it.
	for _, name := range []string{"exec", "shell"} {
		if command, _, err := cmd.Find([]string{name}); err != nil || command.Name() != name || command.Parent() != cmd {
			t.Fatalf("find root %s: command=%v err=%v", name, command, err)
		}
	}
	for _, unavailableAtRoot := range []string{"box", "terminal", "provider", "job", "harness", "hooks", "audit", "server"} {
		command, _, err := cmd.Find([]string{unavailableAtRoot})
		if err == nil && command.Name() == unavailableAtRoot {
			t.Fatalf("root command still exposes %q", unavailableAtRoot)
		}
	}
	for _, child := range []string{"box", "terminal", "exec", "provider", "job", "harness", "audit", "server"} {
		command, args, err := cmd.Find([]string{"admin", child})
		if err != nil || len(args) != 0 || command.Name() != child {
			t.Fatalf("find admin child %q: command=%v args=%v err=%v", child, command, args, err)
		}
	}
	if command, _, err := cmd.Find([]string{"debug"}); err == nil && command.Name() == "debug" {
		t.Fatal("root command still exposes renamed debug command")
	}
}

func TestRootCommandDisablesCommandSorting(t *testing.T) {
	if cobra.EnableCommandSorting {
		t.Fatal("Cobra command sorting is enabled")
	}
}

func TestProjectIDDefaultsToDefaultAlias(t *testing.T) {
	app := &App{projectID: defaultProjectAlias}

	projectID, err := app.projectIDValue()
	if err != nil {
		t.Fatalf("projectIDValue: %v", err)
	}
	if projectID != "default" {
		t.Fatalf("projectID = %s", projectID)
	}
}

func TestRootCommandRejectsInvalidOutputFormat(t *testing.T) {
	cmd := NewRootCommand()
	cmd.SetArgs([]string{"--output", "yaml", "admin", "box", "ls"})

	if err := cmd.Execute(); err == nil {
		t.Fatal("execute error = nil, want invalid output error")
	}
}

func TestListSubcommandsUseLSWithListAlias(t *testing.T) {
	root := NewRootCommand()
	paths := [][]string{
		{"admin", "box", "ls"},
		{"admin", "terminal", "ls"},
		{"admin", "exec", "ls"},
		{"admin", "pool", "ls"},
		{"pool", "ls"},
		{"admin", "provider", "ls"},
		{"admin", "job", "ls"},
		{"secret", "ls"},
		{"admin", "binding", "ls"},
		{"secret", "request", "ls"},
		{"admin", "harness", "ls"},
		{"admin", "harness", "secret", "ls"},
	}

	for _, path := range paths {
		cmd, args, err := root.Find(path)
		if err != nil {
			t.Fatalf("find %v: %v", path, err)
		}
		if len(args) != 0 {
			t.Fatalf("find %v returned args %v", path, args)
		}
		if cmd.Name() != "ls" {
			t.Fatalf("find %v returned command %q, want ls", path, cmd.Name())
		}

		aliasPath := append(append([]string(nil), path[:len(path)-1]...), "list")
		aliasCmd, aliasArgs, err := root.Find(aliasPath)
		if err != nil {
			t.Fatalf("find alias %v: %v", aliasPath, err)
		}
		if len(aliasArgs) != 0 {
			t.Fatalf("find alias %v returned args %v", aliasPath, aliasArgs)
		}
		if aliasCmd != cmd {
			t.Fatalf("find alias %v returned %q, want %q", aliasPath, aliasCmd.CommandPath(), cmd.CommandPath())
		}
	}
}

func TestSandboxListQuietCommandPrintsFullIDsOnly(t *testing.T) {
	const sandboxID = "sbx_9qk5n25t2hh2rv00"
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/projects/project-1/sandboxes" {
			t.Fatalf("path = %q, want project sandboxes path", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sandboxes":[` + testSandboxJSON(sandboxID, "alpha", "2026-06-17T00:00:00Z", "2026-06-17T00:00:01Z") + `]}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "box", "list", "-q"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute sandbox list -q: %v", err)
	}
	if got := out.String(); got != sandboxID+"\n" {
		t.Fatalf("quiet output = %q, want full sandbox ID only", got)
	}
}

func TestTerminalListUsesAdminCommand(t *testing.T) {
	var requested bool
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		requested = true
		if got := r.URL.Path; got != "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs" {
			t.Fatalf("path = %q, want sandbox exec path", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"execs":[]}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "terminal", "ls", "sbx_h1ssjzhp60emtc2n"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute terminal list: %v", err)
	}
	if !requested {
		t.Fatal("expected terminal list request")
	}
	if output := out.String(); !strings.Contains(output, "ID") || !strings.Contains(output, "AGENT") || !strings.Contains(output, "STATUS") {
		t.Fatalf("terminal list output = %q, want table header", output)
	}
}

func TestTerminalCreateFallsBackWhenStartResponseIsTruncated(t *testing.T) {
	const terminalID = "terminal-full-id"
	var created, started, listed bool
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs":
			created = true
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"exec":{"id":"` + terminalID + `","status":"starting","command":["/bin/bash"],"workdir":"/workspace","tty":true,"createdAt":"2026-01-01T00:00:00Z"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs/"+terminalID+"/start":
			started = true
			_, _ = w.Write([]byte(`{`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs/"+terminalID:
			listed = true
			_, _ = w.Write([]byte(`{"id":"` + terminalID + `","status":"running","command":["/bin/bash"],"workdir":"/workspace","tty":true,"createdAt":"2026-01-01T00:00:00Z"}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "terminal", "create", "sbx_h1ssjzhp60emtc2n"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute terminal create: %v", err)
	}
	if !created || !started || !listed {
		t.Fatalf("requests created=%v started=%v listed=%v, want all true", created, started, listed)
	}
	output := out.String()
	if !strings.Contains(output, terminalID) || !strings.Contains(output, "running") {
		t.Fatalf("terminal create output = %q, want fallback terminal row", output)
	}
}

// "primary" is the sandbox-agent's virtual exec id: it must reach the agent
// verbatim, without being matched against the exec listing as a short id, and
// the agent's own rejection is what the user sees.
func TestTerminalAttachPrimaryUsesVirtualExecID(t *testing.T) {
	var attachPath string
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		// Every terminal attach asks what the discobox's sources are, to push
		// the commits made here into its origin (ADR 26-09-05-008 on automatic push).
		// This one has none.
		if strings.HasSuffix(r.URL.Path, "/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"sbx_h1ssjzhp60emtc2n","projectId":"project-1","createdByUserId":"user-1","displayName":"box","config":{"name":"box","image":""},"runtime":{"state":"ready","desiredState":"present","generation":1,"observedGeneration":1},"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/attach") {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		attachPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"sandbox exec ex_1 has ended with exit code 0 and its session is no longer available to attach"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "terminal", "attach", "sbx_h1ssjzhp60emtc2n", "primary"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("execute terminal attach primary error = nil")
	}
	if want := "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs/primary/attach"; attachPath != want {
		t.Fatalf("attach path = %q, want %q", attachPath, want)
	}
	if got := err.Error(); !strings.Contains(got, "has ended with exit code 0") {
		t.Fatalf("execute terminal attach primary error = %q", got)
	}
}

// `discobox attach` is the root-command shortcut for `admin terminal attach
// DISCOBOX primary`: it must reach the same virtual primary exec, and
// nothing between the two may change which exec that is.
func TestAttachUsesVirtualPrimaryExecID(t *testing.T) {
	var attachPath string
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		// Every terminal attach asks what the discobox's sources are, to push
		// the commits made here into its origin (ADR 26-09-05-008 on automatic push).
		// This one has none.
		if strings.HasSuffix(r.URL.Path, "/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"sbx_h1ssjzhp60emtc2n","projectId":"project-1","createdByUserId":"user-1","displayName":"box","config":{"name":"box","image":""},"runtime":{"state":"ready","desiredState":"present","generation":1,"observedGeneration":1},"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/attach") {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		attachPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"sandbox exec ex_1 has ended with exit code 0 and its session is no longer available to attach"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "attach", "sbx_h1ssjzhp60emtc2n"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("execute attach error = nil")
	}
	if want := "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs/primary/attach"; attachPath != want {
		t.Fatalf("attach path = %q, want %q", attachPath, want)
	}
	if got := err.Error(); !strings.Contains(got, "has ended with exit code 0") {
		t.Fatalf("execute attach error = %q", got)
	}
}

func TestTerminalCreateTextPlainErrorIncludesBody(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte("sandbox worker is not assigned\n"))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "terminal", "create", "sbx_h1ssjzhp60emtc2n"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("execute terminal create error = nil")
	}
	if got := err.Error(); !strings.Contains(got, "409") || !strings.Contains(got, "sandbox worker is not assigned") {
		t.Fatalf("execute terminal create error = %q", got)
	}
}

func TestTerminalCreateEnvSupportsShortFlagAndShellLookup(t *testing.T) {
	const terminalID = "terminal-full-id"
	t.Setenv("SHELL_ENV_VALUE", "from-shell")
	var env map[string]string
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs":
			var body struct {
				Env map[string]string `json:"env"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			env = body.Env
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"exec":{"id":"` + terminalID + `","status":"starting","command":["/bin/bash"],"workdir":"/workspace","tty":true,"createdAt":"2026-01-01T00:00:00Z"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs/"+terminalID+"/start":
			_, _ = w.Write([]byte(`{"id":"` + terminalID + `","status":"running","command":["/bin/bash"],"workdir":"/workspace","createdAt":"2026-01-01T00:00:00Z"}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "terminal", "create", "sbx_h1ssjzhp60emtc2n", "-e", "EXPLICIT=value", "-e", "SHELL_ENV_VALUE"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute terminal create: %v", err)
	}
	if got := env["EXPLICIT"]; got != "value" {
		t.Fatalf("EXPLICIT env = %q, want value", got)
	}
	if got := env["SHELL_ENV_VALUE"]; got != "from-shell" {
		t.Fatalf("SHELL_ENV_VALUE env = %q, want from-shell", got)
	}
}

func TestHarnessSetDefaultCommand(t *testing.T) {
	const harnessID = "harness-full-id"
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/harness-configs":
			// Selector resolution lists configs to match a slug or name first; an
			// unrecognized value like a full ID falls through unchanged.
			_, _ = w.Write([]byte(`{"harnessConfigs":[]}`))
		case r.Method == http.MethodPut && r.URL.Path == "/projects/project-1/harness-configs/"+harnessID+"/default":
			_, _ = w.Write([]byte(`{"id":"project-1","ownerUserId":"user-1","name":"Project","default":true,"defaultHarnessConfigId":"` + harnessID + `","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
		default:
			t.Fatalf("request = %s %s, want list then PUT set-default path", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "harness", "set-default", harnessID})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute set-default: %v", err)
	}
	if got, want := out.String(), "default harness config set to "+harnessID+"\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestSecretCreateCommandSendsSecretValue(t *testing.T) {
	var posted map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/secrets" {
			t.Fatalf("request = %s %s, want POST create secret path", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"secret-1","projectId":"project-1","name":"github","type":"token","maxBindingTTLSeconds":7200,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "create", "--name", "github", "--type", "token", "--max-binding-ttl", "7200", "--token", "token-value",
		"--route", "githubcopilot.com", "--route", "github.com/repos"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute secret create: %v", err)
	}
	wantRoutes := []any{
		map[string]any{"hosts": []any{"githubcopilot.com"}},
		map[string]any{"hosts": []any{"github.com"}, "paths": []any{"/repos"}},
	}
	if !reflect.DeepEqual(posted["routes"], wantRoutes) {
		t.Fatalf("posted routes = %#v, want both --route values in order", posted["routes"])
	}
	if _, sent := posted["host"]; posted["name"] != "github" || posted["type"] != "token" || sent {
		t.Fatalf("posted body = %#v", posted)
	}
	// The limit travels under the name that says what it is: the longest a
	// binding of this credential may last, not a default anything may exceed.
	if posted["maxBindingTTLSeconds"] != float64(7200) {
		t.Fatalf("posted binding limit = %#v, want 7200 under maxBindingTTLSeconds", posted["maxBindingTTLSeconds"])
	}
	value, ok := posted["value"].(map[string]any)
	if !ok || value["token"] != "token-value" {
		t.Fatalf("posted value = %#v, want token", posted["value"])
	}
	if output := out.String(); !strings.Contains(output, "github") || strings.Contains(output, "token-value") {
		t.Fatalf("secret output = %q, want metadata without secret value", output)
	}
}

func TestSecretRequestApproveCommandSendsSelectedSecretID(t *testing.T) {
	const (
		requestID = "request-1"
		secretID  = "secret-1"
	)
	var approved map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/secret-requests/"+requestID+"/approve":
			if err := json.NewDecoder(r.Body).Decode(&approved); err != nil {
				t.Fatalf("decode approve body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"` + requestID + `","projectId":"project-1","requestedBy":"user-1","status":"approved","secretId":"` + secretID + `","use":{"outcome":"approved"},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/"+requestID:
			_, _ = w.Write([]byte(pendingRequestJSON(requestID, "use")))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-bindings":
			_, _ = w.Write([]byte(`{"secretBindings":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets":
			_, _ = w.Write([]byte(`{"secrets":[{"id":"` + secretID + `","projectId":"project-1","name":"selected","type":"token","maxBindingTTLSeconds":3600,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}]}`))
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "approve", requestID, "--secret", secretID, "--for", "600"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute secret request approve: %v", err)
	}
	if approved["secretId"] != secretID || usePart(approved)["ttlSeconds"] != float64(600) || usePart(approved)["decision"] != "approve" {
		t.Fatalf("approve body = %#v", approved)
	}
	if output := out.String(); !strings.Contains(output, requestID) || !strings.Contains(output, "approved") {
		t.Fatalf("approve output = %q, want approved request", output)
	}
}

// A lifetime is typed the way it is said. 604800 is not a week to anybody, and
// the window's picker offers weeks — so the flag takes them too, and a bare
// number of seconds still means what it always did.
func TestSecretRequestApproveTakesALifetimeInWords(t *testing.T) {
	const (
		requestID = "request-1"
		secretID  = "secret-1"
	)
	var approved map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/secret-requests/"+requestID+"/approve":
			if err := json.NewDecoder(r.Body).Decode(&approved); err != nil {
				t.Fatalf("decode approve body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"` + requestID + `","projectId":"project-1","requestedBy":"user-1","status":"approved","secretId":"` + secretID + `","createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/"+requestID:
			_, _ = w.Write([]byte(`{"id":"` + requestID + `","projectId":"project-1","requestedBy":"agent:sbx-1","status":"pending","createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets":
			_, _ = w.Write([]byte(`{"secrets":[{"id":"` + secretID + `","projectId":"project-1","name":"selected","type":"token","maxBindingTTLSeconds":0,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}]}`))
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "approve", requestID, "--secret", secretID, "--for", "1w"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute secret request approve: %v", err)
	}
	if usePart(approved)["ttlSeconds"] != float64(604800) {
		t.Fatalf("approve body = %#v, want a week in seconds", approved)
	}

	// What is not a lifetime is refused here, where it can be retyped, rather
	// than sent as something else.
	cmd = NewRootCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "approve", requestID, "--secret", secretID, "--for", "a while"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("a lifetime nobody can read was accepted")
	}
	if !strings.Contains(err.Error(), "--for") || !strings.Contains(err.Error(), "1h, 90m, 3d, 2w, 1mo, or forever") {
		t.Fatalf("error = %q, want it to name the flag and the spellings that work", err)
	}
}

// A request that names a project secret is answered by that secret: approve
// needs --secret only when the name is no project secret's, or to choose
// another, as its help says.
func TestSecretRequestApproveAnswersWithTheSecretTheRequestNames(t *testing.T) {
	const (
		requestID = "request-1"
		secretID  = "secret-1"
	)
	var approved map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/secret-requests/"+requestID+"/approve":
			if err := json.NewDecoder(r.Body).Decode(&approved); err != nil {
				t.Fatalf("decode approve body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"` + requestID + `","projectId":"project-1","requestedBy":"user-1","status":"approved","secretId":"` + secretID + `","use":{"outcome":"approved"},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/"+requestID:
			_, _ = w.Write([]byte(strings.Replace(pendingRequestJSON(requestID, "use"), `"envName"`, `"name":"plainsecret","envName"`, 1)))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-bindings":
			_, _ = w.Write([]byte(`{"secretBindings":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets":
			_, _ = w.Write([]byte(`{"secrets":[{"id":"` + secretID + `","projectId":"project-1","name":"plainsecret","type":"token","maxBindingTTLSeconds":3600,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}]}`))
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "approve", requestID})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute secret request approve: %v", err)
	}
	if approved["secretId"] != secretID {
		t.Fatalf("approve body secretId = %#v, want %q, the project secret the request names", approved["secretId"], secretID)
	}
}

// A request whose name is no project secret's, one several share, or that
// names none, is refused before anything is sent, saying to pass --secret:
// the server's "secret ID is required" names a field the person never sees.
func TestSecretRequestApproveAsksForSecretWhenTheRequestNamesNoProjectSecret(t *testing.T) {
	const requestID = "request-1"
	for _, tc := range []struct{ name, request, want string }{
		{"unknown name", namedRequestJSON(requestID, "other", "use"), `names "other", which no project secret is named; pass --secret`},
		{"shared name", namedRequestJSON(requestID, "shared", "use"), `names "shared", which more than one secret is named (secret-2, secret-3); pass --secret`},
		{"no name", pendingRequestJSON(requestID, "use"), "names no secret; pass --secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/"+requestID:
					_, _ = w.Write([]byte(tc.request))
				case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets":
					_, _ = w.Write([]byte(requestSecretsJSON))
				default:
					t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
				}
			}))
			t.Cleanup(server.Close)

			cmd := NewRootCommand()
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "approve", requestID})
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// requestSecretsJSON is a project's secrets: plainsecret alone, and two named
// shared.
const requestSecretsJSON = `{"secrets":[` +
	`{"id":"secret-1","projectId":"project-1","name":"plainsecret","type":"token","maxBindingTTLSeconds":3600,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"},` +
	`{"id":"secret-2","projectId":"project-1","name":"shared","type":"token","maxBindingTTLSeconds":3600,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"},` +
	`{"id":"secret-3","projectId":"project-1","name":"shared","type":"token","maxBindingTTLSeconds":3600,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}]}`

// get previews a request with the secret approve would answer it with, and
// with none where approve would refuse: the request still shows. --replaces
// needs a secret to rebind to, and a pending request.
func TestSecretRequestGetPreviewsNoSecretWhereApproveWouldRefuse(t *testing.T) {
	const requestID = "request-1"
	request := namedRequestJSON(requestID, "other", "use")
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/"+requestID:
			_, _ = w.Write([]byte(request))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets":
			_, _ = w.Write([]byte(requestSecretsJSON))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/bound-secrets":
			_, _ = w.Write([]byte(`{"boundSecrets":[]}`))
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	get := func(args ...string) (string, error) {
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "get", requestID}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	out, err := get()
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !strings.Contains(out, "CREDENTIAL") || strings.Contains(out, "REPLACES") {
		t.Fatalf("output = %q, want the request with no replacement preview", out)
	}
	if _, err := get("--replaces", "bind_1"); err == nil || !strings.Contains(err.Error(), `names "other", which no project secret is named; pass --secret`) {
		t.Fatalf("get --replaces err = %v, want the request's own reason and --secret", err)
	}
	request = strings.Replace(request, `"status":"pending"`, `"status":"approved"`, 1)
	if _, err := get("--replaces", "bind_1"); err == nil || !strings.Contains(err.Error(), "is already approved") {
		t.Fatalf("get --replaces on an approved request err = %v, want it said to be answered", err)
	}
}

// Said nothing about the lifetime, approve sends none: the server grants what
// the agent asked for, else an hour, within the secret's limit — what the
// window opens on. It reads the request first: which parts it has decides
// what the answer must say (ADR 26-11-02-022 §4), and the secret it names
// answers it. --for still says one.
func TestSecretRequestApproveLeavesTheLifetimeToTheServer(t *testing.T) {
	const (
		requestID = "request-1"
		secretID  = "secret-1"
	)
	var approved map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/secret-requests/"+requestID+"/approve":
			approved = nil
			if err := json.NewDecoder(r.Body).Decode(&approved); err != nil {
				t.Fatalf("decode approve body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"` + requestID + `","projectId":"project-1","requestedBy":"agent:sbx-1","status":"approved","secretId":"` + secretID + `","createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/"+requestID:
			_, _ = w.Write([]byte(namedRequestJSON(requestID, "github", "use")))
		case serveApproveSecretReads(w, r):
		default:
			t.Fatalf("approving made another request first: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "approve", requestID})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute secret request approve: %v", err)
	}
	if _, sent := usePart(approved)["ttlSeconds"]; sent {
		t.Fatalf("approve body = %#v, want the lifetime left to the server", approved)
	}

	cmd = NewRootCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "approve", requestID, "--for", "1h"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute secret request approve: %v", err)
	}
	if usePart(approved)["ttlSeconds"] != float64(3600) {
		t.Fatalf("approve body = %#v, want --for sent", approved)
	}
}

func TestHarnessListShowsProjectDefault(t *testing.T) {
	const defaultHarnessID = "harness-default-full-id"
	requested := map[string]int{}
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		requested[r.Method+" "+r.URL.Path]++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/harness-configs":
			_, _ = w.Write([]byte(`{"harnessConfigs":[` +
				`{"id":"harness-other-full-id","projectId":"project-1","slug":"other","name":"Other","builtIn":false,"runCommand":["other"],"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"},` +
				`{"id":"` + defaultHarnessID + `","projectId":"project-1","slug":"codex","name":"Codex","builtIn":true,"runCommand":["codex"],"createdAt":"2026-01-01T00:01:00Z","updatedAt":"2026-01-01T00:01:00Z"}` +
				`]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1":
			_, _ = w.Write([]byte(`{"id":"project-1","ownerUserId":"user-1","name":"Project","default":true,"defaultHarnessConfigId":"` + defaultHarnessID + `","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/project-1/harness-sign-in-states":
			_, _ = w.Write([]byte(`{"states":[{"harnessConfigId":"` + defaultHarnessID + `","state":"signedOut","unmet":[{"variables":["OPENAI_API_KEY"]}],"clientSignIn":true,"maySignIn":true}]}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "harness", "ls"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute harnesses list: %v", err)
	}
	if requested[http.MethodGet+" /projects/project-1"] != 1 {
		t.Fatalf("project requests = %d, want 1", requested[http.MethodGet+" /projects/project-1"])
	}
	output := out.String()
	if !strings.Contains(output, "DEFAULT") {
		t.Fatalf("output = %q, want DEFAULT column", output)
	}
	if !strings.Contains(output, defaultHarnessID+"  codex  Codex  yes      not signed in") {
		t.Fatalf("output = %q, want the default harness marked yes, and not signed in", output)
	}
	if strings.Contains(output, "Other  yes") {
		t.Fatalf("output = %q, non-default harness marked default", output)
	}
}

func TestParseHarnessFileFlagsInlineContent(t *testing.T) {
	files, err := parseHarnessFileFlags([]string{`.claude/settings.json={"theme":"dark"}`}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(files) != 1 || files[0].Path != ".claude/settings.json" || files[0].Content != `{"theme":"dark"}` {
		t.Fatalf("files = %#v", files)
	}
}

func TestParseHarnessFileFlagsLocalFileContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"theme":"dark"}`), 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}

	files, err := parseHarnessFileFlags([]string{".claude/settings.json=@" + path}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(files) != 1 || files[0].Path != ".claude/settings.json" || files[0].Content != `{"theme":"dark"}` {
		t.Fatalf("files = %#v", files)
	}
}

func TestParseHarnessFileFlagsRejectsMissingEquals(t *testing.T) {
	if _, err := parseHarnessFileFlags([]string{"no-equals-sign"}, nil); err == nil {
		t.Fatalf("expected error for missing '='")
	}
}

func TestParseHarnessFileFlagsWithCreateOnlyPaths(t *testing.T) {
	files, err := parseHarnessFileFlags(
		[]string{`.claude/settings.json={"theme":"dark"}`, ".github/config=ok"},
		[]string{".claude/settings.json"},
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("files = %#v", files)
	}
	if files[0].Path != ".claude/settings.json" || !files[0].CreateOnly.Or(false) {
		t.Fatalf("files = %#v", files)
	}
	if files[1].Path != ".github/config" || files[1].CreateOnly.Or(false) {
		t.Fatalf("files = %#v", files)
	}
}

func TestParseHarnessFileFlagsRejectsMissingCreateOnlyMatch(t *testing.T) {
	if _, err := parseHarnessFileFlags([]string{".claude/settings.json={\"theme\":\"dark\"}"}, []string{".does-not-exist"}); err == nil {
		t.Fatalf("expected error for missing --file match")
	}
}

func TestHarnessCreateSendsCreateOnlyFileFlag(t *testing.T) {
	const harnessID = "harness-full-id"
	var gotFiles []apimodel.HarnessConfigFile
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/harness-configs" {
			t.Fatalf("request = %s %s, want create harness config path", r.Method, r.URL.Path)
		}
		var body struct {
			Files []apimodel.HarnessConfigFile `json:"fileOverrides"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode create body: %v", err)
		}
		gotFiles = body.Files
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + harnessID + `","projectId":"project-1","slug":"custom","name":"Custom","builtIn":false,"runCommand":["claude"],"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--server", server.URL, "--project", "project-1", "admin", "harness", "create",
		"--name", "Custom", "--bundle", "example.com/custom:latest",
		"--file", `.claude/settings.json={"theme":"dark"}`,
		"--create-only-file", ".claude/settings.json",
		"--file", ".github/config=ok",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute harness create: %v", err)
	}

	claudeIndex := -1
	githubIndex := -1
	for i, file := range gotFiles {
		switch file.Path {
		case ".claude/settings.json":
			claudeIndex = i
		case ".github/config":
			githubIndex = i
		}
	}
	if claudeIndex < 0 || githubIndex < 0 {
		t.Fatalf("files sent to server = %#v", gotFiles)
	}
	if !gotFiles[claudeIndex].CreateOnly.Or(false) || gotFiles[githubIndex].CreateOnly.Or(false) {
		t.Fatalf("files sent to server = %#v", gotFiles)
	}
}

func TestHarnessCreateSendsFilesFlag(t *testing.T) {
	const harnessID = "harness-full-id"
	var gotFiles []apimodel.HarnessConfigFile
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/harness-configs" {
			t.Fatalf("request = %s %s, want create harness config path", r.Method, r.URL.Path)
		}
		var body struct {
			Files []apimodel.HarnessConfigFile `json:"fileOverrides"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode create body: %v", err)
		}
		gotFiles = body.Files
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + harnessID + `","projectId":"project-1","slug":"custom","name":"Custom","builtIn":false,"runCommand":["claude"],"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--server", server.URL, "--project", "project-1", "admin", "harness", "create",
		"--name", "Custom", "--bundle", "example.com/custom:latest",
		"--file", `.claude/settings.json={"theme":"dark"}`,
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute harness create: %v", err)
	}
	if len(gotFiles) != 1 || gotFiles[0].Path != ".claude/settings.json" || gotFiles[0].Content != `{"theme":"dark"}` {
		t.Fatalf("files sent to server = %#v", gotFiles)
	}
}

// A harness is registered as a bundle, whose labels are its manifest, beside
// the image its discoboxes run; one registered before bundles is given a
// bundle by update.
func TestHarnessCreateAndUpdateSendTheBundle(t *testing.T) {
	const harnessID = "harness-full-id"
	var gotCreate, gotUpdate map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/harness-configs" {
			_, _ = w.Write([]byte(`{"harnessConfigs":[]}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/harness-configs/"+harnessID {
			_, _ = w.Write([]byte(`{"id":"` + harnessID + `","revision":3,"projectId":"project-1","slug":"custom","name":"Custom","builtIn":false,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/harness-configs":
			gotCreate = body
		case r.Method == http.MethodPatch && r.URL.Path == "/projects/project-1/harness-configs/"+harnessID:
			gotUpdate = body
		default:
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"id":"` + harnessID + `","projectId":"project-1","slug":"custom","name":"Custom","builtIn":false,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(server.Close)

	for _, args := range [][]string{
		{"create", "--name", "Custom", "--bundle", "example.com/custom:v1"},
		{"update", harnessID, "--bundle", "example.com/custom:v2"},
	} {
		cmd := NewRootCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1", "admin", "harness"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute harnesses %s: %v", args[0], err)
		}
	}
	if _, image := gotCreate["image"]; gotCreate["bundle"] != "example.com/custom:v1" || image {
		t.Fatalf("create body = %v, want the bundle and no image", gotCreate)
	}
	if gotUpdate["revision"] != float64(3) {
		t.Fatalf("update did not retain read revision: %v", gotUpdate)
	}
	if gotUpdate["bundle"] != "example.com/custom:v2" {
		t.Fatalf("update body = %v, want the bundle", gotUpdate)
	}
}

func TestWriteSandboxesShowSourceColumn(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	sandboxes := []apimodel.Sandbox{
		{
			ID: "sandbox-1",
			Config: apimodel.SandboxConfig{Name: "alpha", Source: apiclientgen.NewOptGitSource(apimodel.GitSource{
				LocalDirectory: apiclientgen.NewOptString("/home/darren/src/disco2"),
			})},
			CreatedAt: time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC),
		},
		{
			ID:        "sandbox-2",
			Config:    apimodel.SandboxConfig{Name: "beta"},
			CreatedAt: time.Date(2026, 6, 17, 0, 0, 1, 0, time.UTC),
		},
	}

	if err := app.writeSandboxes(cmd, sandboxes, nil, false); err != nil {
		t.Fatalf("writeSandboxes: %v", err)
	}
	output := out.String()
	for _, want := range []string{"SOURCE", "/home/darren/src/disco2"} {
		if !strings.Contains(output, want) {
			t.Fatalf("sandboxes output = %q, want %q", output, want)
		}
	}
}

func TestWriteSandboxesTableIncludesErrorMessage(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	err := app.writeSandboxes(cmd, []apimodel.Sandbox{{
		ID:        "sandbox-1",
		Config:    apimodel.SandboxConfig{Name: "alpha"},
		CreatedAt: time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 6, 17, 0, 0, 1, 0, time.UTC),
		Runtime: apimodel.SandboxRuntime{
			State:        "failed",
			DesiredState: "running",
			DisplayState: apiclientgen.NewOptSandboxRuntimeDisplayState("error"),
			ErrorMessage: apiclientgen.NewOptString("worker-agent request failed: git clone failed"),
			Generation:   1,
		},
	}}, nil, false)
	if err != nil {
		t.Fatalf("writeSandboxes: %v", err)
	}

	output := out.String()
	for _, want := range []string{"STATE", "error", "ERROR", "worker-agent request failed: git clone failed"} {
		if !strings.Contains(output, want) {
			t.Fatalf("sandboxes output = %q, want %q", output, want)
		}
	}
	for _, unwanted := range []string{"DESIRED", "GENERATION", "OBSERVED"} {
		if strings.Contains(output, unwanted) {
			t.Fatalf("sandboxes output = %q, did not want column %q", output, unwanted)
		}
	}
}

// DISK is what each discobox holds, from its pool agent's last sweep, and a
// "-" rather than 0B for one no sweep has measured.
func TestWriteSandboxesTableShowsEachDiscoboxsDisk(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	var measured, unmeasured apimodel.Sandbox
	if err := measured.UnmarshalJSON([]byte(sandboxRuntime("sandbox-1", "alpha", busySandboxResources))); err != nil {
		t.Fatalf("decode measured: %v", err)
	}
	if err := unmeasured.UnmarshalJSON([]byte(sandboxRuntime("sandbox-2", "beta", ""))); err != nil {
		t.Fatalf("decode unmeasured: %v", err)
	}
	if err := app.writeSandboxes(cmd, []apimodel.Sandbox{measured, unmeasured}, nil, false); err != nil {
		t.Fatalf("writeSandboxes: %v", err)
	}

	disk := map[string]string{}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	at := strings.Index(lines[0], "DISK")
	if at < 0 {
		t.Fatalf("sandboxes output = %q, want a DISK column", out.String())
	}
	for _, line := range lines[1:] {
		disk[strings.Fields(line)[0]] = strings.Fields(line[at:])[0]
	}
	if got, want := disk["sandbox-1"], "2.9GiB"; got != want {
		t.Fatalf("sandbox-1 DISK = %q, want %q\n%s", got, want, out.String())
	}
	if got, want := disk["sandbox-2"], "-"; got != want {
		t.Fatalf("sandbox-2 DISK = %q, want %q\n%s", got, want, out.String())
	}
}

// A repair in flight lists as `repairing`, and one nobody typed says beside it
// what set it off and the failure it answers: recording the repair cleared the
// error the row had (ADR 26-10-12-711 §8).
func TestWriteSandboxesTableShowsARepairAndWhatItAnswers(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	err := app.writeSandboxes(cmd, []apimodel.Sandbox{{
		ID:        "sandbox-1",
		Config:    apimodel.SandboxConfig{Name: "alpha"},
		CreatedAt: time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC),
		Runtime: apimodel.SandboxRuntime{
			State:              "failed",
			DesiredState:       "present",
			DisplayState:       apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateRepairing),
			Generation:         2,
			ObservedGeneration: 1,
			AutomaticRepair: apiclientgen.NewOptSandboxAutomaticRepair(apimodel.SandboxAutomaticRepair{
				Generation: 2,
				StartedAt:  time.Date(2026, 6, 17, 0, 0, 1, 0, time.UTC),
				Trigger:    "ssh",
				Failure:    apiclientgen.NewOptString("create container: EOF"),
			}),
		},
	}}, nil, false)
	if err != nil {
		t.Fatalf("writeSandboxes: %v", err)
	}

	output := out.String()
	for _, want := range []string{"repairing", "ssh found it failed with no container (create container: EOF)"} {
		if !strings.Contains(output, want) {
			t.Fatalf("sandboxes output = %q, want %q", output, want)
		}
	}
}

func TestJobsCommandListsProjectJobs(t *testing.T) {
	const jobID = "job_9qk5n25t2hh2rv00"
	const resourceID = "sbx_hqnk550g3821ck00"
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/projects/project-1/jobs" {
			t.Fatalf("path = %q, want project jobs path", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jobs":[{"id":"` + jobID + `","type":"sandbox.reconcile","status":"failed","attempts":1,"error":"failed to launch sandbox because the worker container exited before it could register with the control plane","resourceType":"sandbox","resourceId":"` + resourceID + `","scheduledAt":"2026-06-17T00:00:00Z","createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}]}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "jobs"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute jobs: %v", err)
	}
	output := out.String()
	for _, want := range []string{"ID", "CREATED", "ERROR", jobID, "sandbox.reconcile", "failed", "sandbox/" + resourceID, "failed to launch sandbox"} {
		if !strings.Contains(output, want) {
			t.Fatalf("jobs output = %q, want %q", output, want)
		}
	}
	if strings.Contains(output, "UPDATED") || strings.Contains(output, "updatedAt") {
		t.Fatalf("jobs output = %q, did not expect updated column", output)
	}
}

func TestJobsParentQuietCommandPrintsFullIDsOnly(t *testing.T) {
	const jobID = "job_9qk5n25t2hh2rv00"
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/projects/project-1/jobs" {
			t.Fatalf("path = %q, want project jobs path", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jobs":[{"id":"` + jobID + `","type":"sandbox.reconcile","status":"pending","attempts":0,"resourceType":"sandbox","resourceId":"sandbox-1","scheduledAt":"2026-06-17T00:00:00Z","createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}]}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "jobs", "-q"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute jobs -q: %v", err)
	}
	if got := out.String(); got != jobID+"\n" {
		t.Fatalf("quiet output = %q, want full job ID only", got)
	}
}

// TestJobsTableSortsByRecencyDescending covers the default listing order shared
// by every CLI listing: most recently updated first, falling back to the
// creation time for records with no update time.
func TestJobsTableSortsByRecencyDescending(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	// Created last, but updated longest ago, so it sorts last.
	staleID := "job_9qk5n25t2hh2rv00"
	// Never updated, so its creation time orders it.
	createdOnlyID := "job_hqnk550g3821ck00"
	freshID := "job_rt3m5n8p1c42vk00"
	job := func(id, resource string, createdAt, updatedAt time.Time) apimodel.Job {
		return apimodel.Job{
			ID:           id,
			Type:         "worker.reconcile",
			Status:       apiclientgen.JobStatusCompleted,
			Attempts:     1,
			ResourceType: "worker",
			ResourceId:   resource,
			CreatedAt:    createdAt,
			UpdatedAt:    updatedAt,
		}
	}
	jobs := []apimodel.Job{
		job(staleID, "worker-stale", time.Date(2026, 6, 17, 3, 0, 0, 0, time.UTC), time.Date(2026, 6, 17, 4, 0, 0, 0, time.UTC)),
		job(createdOnlyID, "worker-created-only", time.Date(2026, 6, 17, 6, 0, 0, 0, time.UTC), time.Time{}),
		job(freshID, "worker-fresh", time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC), time.Date(2026, 6, 17, 8, 0, 0, 0, time.UTC)),
	}

	if err := app.writeJobs(cmd, jobs); err != nil {
		t.Fatalf("writeJobs: %v", err)
	}
	output := out.String()
	freshIndex := strings.Index(output, freshID)
	createdOnlyIndex := strings.Index(output, createdOnlyID)
	staleIndex := strings.Index(output, staleID)
	if freshIndex < 0 || createdOnlyIndex < 0 || staleIndex < 0 || freshIndex >= createdOnlyIndex || createdOnlyIndex >= staleIndex {
		t.Fatalf("jobs output = %q, want most recently updated first", output)
	}
	if jobs[0].ID != staleID {
		t.Fatalf("writeJobs mutated input order: %#v", jobs)
	}
}

func TestJobsTableShowsFutureSchedule(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	jobID := "job_9qk5n25t2hh2rv00"
	jobs := []apimodel.Job{
		{
			ID:           jobID,
			Type:         "workerprovider.reconcile",
			Status:       apiclientgen.JobStatusBackoff,
			Attempts:     1,
			ResourceType: "provider",
			ResourceId:   "provider-1",
			ScheduledAt:  time.Now().Add(5 * time.Minute),
			CreatedAt:    time.Now().Add(-1 * time.Minute),
		},
	}

	if err := app.writeJobs(cmd, jobs); err != nil {
		t.Fatalf("writeJobs: %v", err)
	}
	output := out.String()
	for _, want := range []string{"NEXT", jobID, "backoff", "5 minutes from now"} {
		if !strings.Contains(output, want) {
			t.Fatalf("jobs output = %q, want %q", output, want)
		}
	}
}

func TestJobsJSONPreservesResponseOrder(t *testing.T) {
	app := &App{output: "json"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	newerID := "job_9qk5n25t2hh2rv00"
	olderID := "job_hqnk550g3821ck00"
	jobs := []apimodel.Job{
		{ID: newerID, CreatedAt: time.Date(2026, 6, 17, 1, 0, 0, 0, time.UTC)},
		{ID: olderID, CreatedAt: time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC)},
	}

	if err := app.writeJobs(cmd, jobs); err != nil {
		t.Fatalf("writeJobs: %v", err)
	}
	output := out.String()
	newerIndex := strings.Index(output, newerID)
	olderIndex := strings.Index(output, olderID)
	if newerIndex < 0 || olderIndex < 0 || newerIndex > olderIndex {
		t.Fatalf("jobs json output = %q, want response order preserved", output)
	}
}

func TestTruncateTableValueCompactsLongValues(t *testing.T) {
	got := truncateTableValue("first line\nsecond line with a lot of additional detail that should not wrap the table output in normal terminals", 80)
	if strings.Contains(got, "\n") {
		t.Fatalf("truncated value contains newline: %q", got)
	}
	if utf8.RuneCountInString(got) > 80 {
		t.Fatalf("truncated value length = %d, want <= 80: %q", utf8.RuneCountInString(got), got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated value = %q, want ellipsis suffix", got)
	}
}

func TestJobsTableErrorWidthUsesTerminalWidth(t *testing.T) {
	rows := [][]string{{
		"n25t2hh2",
		"sandbox.reconcile",
		"failed",
		"1/1",
		"sandbox/50g3821ck",
		"1 minute ago",
	}}
	got := jobsTableErrorWidth(120, rows)
	if got <= 20 || got >= 80 {
		t.Fatalf("jobsTableErrorWidth() = %d, want terminal-derived width", got)
	}
	if minWidth := jobsTableErrorWidth(40, rows); minWidth != 20 {
		t.Fatalf("jobsTableErrorWidth(small terminal) = %d, want min width 20", minWidth)
	}
	if fallback := jobsTableErrorWidth(0, rows); fallback != 80 {
		t.Fatalf("jobsTableErrorWidth(no terminal) = %d, want fallback width 80", fallback)
	}
}

func TestFormatRelativeTime(t *testing.T) {
	now := time.Date(2026, 6, 17, 4, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		value time.Time
		want  string
	}{
		{name: "second", value: now.Add(-1 * time.Second), want: "1 second ago"},
		{name: "seconds", value: now.Add(-12 * time.Second), want: "12 seconds ago"},
		{name: "minute", value: now.Add(-1 * time.Minute), want: "1 minute ago"},
		{name: "minutes", value: now.Add(-12 * time.Minute), want: "12 minutes ago"},
		{name: "hour", value: now.Add(-1 * time.Hour), want: "1 hour ago"},
		{name: "hours", value: now.Add(-12 * time.Hour), want: "12 hours ago"},
		{name: "day", value: now.Add(-24 * time.Hour), want: "1 day ago"},
		{name: "future", value: now.Add(2 * time.Minute), want: "2 minutes from now"},
		{name: "zero", value: time.Time{}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatRelativeTime(now, tt.value); got != tt.want {
				t.Fatalf("formatRelativeTime() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSandboxGetResolvesShortID(t *testing.T) {
	const fullID = "sbx_9qk5n25t2hh2rv00"
	sandboxJSON := testSandboxJSON(fullID, "alpha", "2026-06-17T00:00:00Z", "2026-06-17T00:00:01Z")
	var sawList bool
	var sawGet bool
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/project-1/sandboxes":
			sawList = true
			_, _ = w.Write([]byte(`{"sandboxes":[` + sandboxJSON + `]}`))
		case "/projects/project-1/sandboxes/" + fullID:
			sawGet = true
			_, _ = w.Write([]byte(sandboxJSON))
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "box", "get", "sbx_9qk5"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute sandbox get: %v", err)
	}
	if !sawList || !sawGet {
		t.Fatalf("sawList=%t sawGet=%t, want both", sawList, sawGet)
	}
	if output := out.String(); !strings.Contains(output, fullID) {
		t.Fatalf("sandbox output = %q, want full ID", output)
	}
}

func TestResolveShortIDMatchesPrefix(t *testing.T) {
	const fullID = "sbx_9qk5n25t2hh2rv00"
	for _, value := range []string{"sbx_9qk5", "sbx_9qk5n25t2hh2rv00", "sbx_9"} {
		t.Run(value, func(t *testing.T) {
			got, err := resolveShortID(value, "sandbox ID", []string{fullID})
			if err != nil {
				t.Fatalf("resolve short id: %v", err)
			}
			if got != fullID {
				t.Fatalf("resolved = %q, want %q", got, fullID)
			}
		})
	}
}

func TestSandboxDeleteContinuesAfterFailure(t *testing.T) {
	var deleted []string
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Method; got != http.MethodDelete {
			t.Fatalf("method = %q, want DELETE", got)
		}
		const prefix = "/projects/project-1/sandboxes/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			t.Fatalf("path = %q, want sandbox delete path", r.URL.Path)
		}
		id := strings.TrimPrefix(r.URL.Path, prefix)
		deleted = append(deleted, id)
		if id == "sandbox-fail" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"title":"delete failed","detail":"sandbox is busy"}`))
			return
		}
		writeSandboxArchive(w)
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "box", "delete", "sandbox-ok-1", "sandbox-fail", "sandbox-ok-2"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("execute sandbox delete error = nil, want aggregate delete failure")
	}
	if got, want := err.Error(), "failed to archive 1 discobox"; got != want {
		t.Fatalf("execute sandbox delete error = %q, want %q", got, want)
	}
	if got, want := strings.Join(deleted, ","), "sandbox-ok-1,sandbox-fail,sandbox-ok-2"; got != want {
		t.Fatalf("deleted order = %q, want %q", got, want)
	}
	if got, want := out.String(), "sandbox-ok-1 archived\nsandbox-ok-2 archived\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	for _, want := range []string{`failed to archive discobox "sandbox-fail"`, "sandbox is busy"} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("stderr = %q, want %q", errOut.String(), want)
		}
	}
}

func TestJobGetCommandShowsError(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/projects/project-1/jobs/job-1" {
			t.Fatalf("path = %q, want project job path", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"job-1","type":"worker.reconcile","status":"failed","attempts":1,"error":"container exited","message":"worker container exited","metadata":{"containerId":"abc123"},"resourceType":"worker","resourceId":"worker-1","scheduledAt":"2026-06-17T00:00:00Z","createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "job", "get", "job-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute job get: %v", err)
	}
	output := out.String()
	for _, want := range []string{"FIELD", "job-1", "failed", "worker/worker-1", "MESSAGE", "worker container exited", "METADATA", `"containerId":"abc123"`, "ERROR", "container exited"} {
		if !strings.Contains(output, want) {
			t.Fatalf("job output = %q, want %q", output, want)
		}
	}
}

func TestJobRunNowCommandForcesJob(t *testing.T) {
	var sawForce bool
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Method; got != http.MethodPost {
			t.Fatalf("method = %q, want POST", got)
		}
		if got := r.URL.Path; got != "/projects/project-1/jobs/job-1/force" {
			t.Fatalf("path = %q, want project job force path", got)
		}
		sawForce = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"job-1","type":"worker.reconcile","status":"pending","attempts":1,"resourceType":"worker","resourceId":"worker-1","scheduledAt":"2026-06-17T00:00:00Z","createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "job", "run-now", "job-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute job run-now: %v", err)
	}
	if !sawForce {
		t.Fatal("job force route was not called")
	}
	output := out.String()
	for _, want := range []string{"FIELD", "job-1", "pending", "worker/worker-1"} {
		if !strings.Contains(output, want) {
			t.Fatalf("job output = %q, want %q", output, want)
		}
	}
}

func TestProjectIDRejectsEmptyExplicitProject(t *testing.T) {
	app := &App{projectID: " "}
	if _, err := app.projectIDValue(); !errors.Is(err, errMissingProject) {
		t.Fatalf("projectIDValue error = %v, want errMissingProject", err)
	}
}

func TestHTTPClientAddsAuthorizationHeader(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(_ http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer token-1" {
			t.Fatalf("authorization header = %q, want bearer token", got)
		}
	}))
	t.Cleanup(server.Close)

	app := &App{serverURL: server.URL, token: "token-1"}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	_, client, err := app.httpClient()
	if err != nil {
		t.Fatalf("http client: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}
}

// Every request of an App goes through the one client it built: over iroh that
// client's idle streams sit on the endpoint's one connection to the peer, and a
// client built per request would leave every earlier one's open there. The
// console asks every two seconds for as long as it is open.
func TestHTTPClientIsBuiltOnce(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)

	app := &App{serverURL: server.URL, token: "token-1"}
	firstURL, first, err := app.httpClient()
	if err != nil {
		t.Fatalf("http client: %v", err)
	}
	secondURL, second, err := app.httpClient()
	if err != nil {
		t.Fatalf("second http client: %v", err)
	}
	if first != second || firstURL != secondURL {
		t.Fatal("the App built a second client for its second request, want the first one again")
	}
}

func TestDebugTransportPrintsRequestAndRedactsAuthorization(t *testing.T) {
	var log bytes.Buffer
	transport := debugTransport{
		out: &log,
		base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if got := req.Header.Get("Authorization"); got != "Bearer token-1" {
				t.Fatalf("authorization header = %q, want bearer token", got)
			}
			return &http.Response{
				Status:     "204 No Content",
				StatusCode: http.StatusNoContent,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://user:pass@example.test/path?x=1", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer token-1")
	req.Header.Set("Content-Type", "application/json")

	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}

	output := log.String()
	for _, want := range []string{
		"> POST http://user:xxxxx@example.test/path?x=1",
		"> Authorization: [REDACTED]",
		"> Content-Type: application/json",
		"< 204 No Content",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("debug output = %q, want %q", output, want)
		}
	}
	if strings.Contains(output, "token-1") || strings.Contains(output, "pass@example") {
		t.Fatalf("debug output leaked secret: %q", output)
	}
}

func TestHTTPClientDebugLogsAddedHeaders(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(_ http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer token-1" {
			t.Fatalf("authorization header = %q, want bearer token", got)
		}
	}))
	t.Cleanup(server.Close)

	var log bytes.Buffer
	app := &App{serverURL: server.URL, token: "token-1", debug: true, errOut: &log}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	_, client, err := app.httpClient()
	if err != nil {
		t.Fatalf("http client: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}

	output := log.String()
	for _, want := range []string{
		"> GET " + server.URL,
		"> Authorization: [REDACTED]",
		"< 200 OK",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("debug output = %q, want %q", output, want)
		}
	}
	if strings.Contains(output, "token-1") {
		t.Fatalf("debug output leaked token: %q", output)
	}
}

func TestDebugTransportPrintsRequestAndResponseBodies(t *testing.T) {
	var log bytes.Buffer
	transport := debugTransport{
		out: &log,
		base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("read request body: %v", err)
			}
			if got, want := string(body), `{"name":"sandbox-1"}`; got != want {
				t.Fatalf("request body = %q, want %q", got, want)
			}
			return &http.Response{
				Status:     "201 Created",
				StatusCode: http.StatusCreated,
				Body:       io.NopCloser(strings.NewReader(`{"id":"sandbox-1"}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://example.test/sandboxes", strings.NewReader(`{"name":"sandbox-1"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}
	if got, want := string(respBody), `{"id":"sandbox-1"}`; got != want {
		t.Fatalf("response body = %q, want %q", got, want)
	}

	output := log.String()
	for _, want := range []string{
		"> body:\n{\"name\":\"sandbox-1\"}\n",
		"< body:\n{\"id\":\"sandbox-1\"}\n",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("debug output = %q, want %q", output, want)
		}
	}
}

func TestDebugTransportDoesNotAddExtraResponseBodyNewline(t *testing.T) {
	var log bytes.Buffer
	transport := debugTransport{
		out: &log,
		base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("{\"ok\":true}\n")),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.test/healthz", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}

	if got, want := log.String(), "> GET http://example.test/healthz\n< 200 OK\n< body:\n{\"ok\":true}\n"; got != want {
		t.Fatalf("debug output = %q, want %q", got, want)
	}
}

func TestRootCommandIncludesServerSubcommand(t *testing.T) {
	cmd := NewRootCommand()
	found, _, err := cmd.Find([]string{"admin", "server"})
	if err != nil {
		t.Fatalf("find server command: %v", err)
	}
	if found == nil || found.Name() != "server" {
		t.Fatalf("server command = %v, want server", found)
	}
	found, _, err = cmd.Find([]string{"admin", "server", "shutdown"})
	if err != nil {
		t.Fatalf("find server shutdown command: %v", err)
	}
	if found == nil || found.Name() != "shutdown" {
		t.Fatalf("server shutdown command = %v, want shutdown", found)
	}
}

func TestServerShutdownWaitCommandWaitsForServerToStop(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/shutdown":
			w.WriteHeader(http.StatusAccepted)
			go func() {
				time.Sleep(20 * time.Millisecond)
				server.Close()
			}()
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "admin", "server", "shutdown", "--wait"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute server shutdown --wait: %v", err)
	}
	if got := out.String(); got != "shutdown complete\n" {
		t.Fatalf("output = %q, want shutdown complete", got)
	}
}

func TestServerShutdownFallsBackToDefaultHTTPWhenSocketMissing(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/shutdown" {
			t.Fatalf("request = %s %s, want POST /shutdown", r.Method, r.URL.Path)
		}
		// The server logs this as why it stopped.
		if reason := r.Header.Get(endpoint.ShutdownReasonHeader); !strings.HasPrefix(reason, "discobox admin server shutdown, from CLI ") {
			t.Errorf("%s = %q, want it to name the admin command", endpoint.ShutdownReasonHeader, reason)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	t.Setenv(serverEnv, "")
	t.Setenv(endpoint.AddressEnv, "")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("PORT", serverURL.Port())

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"admin", "server", "shutdown"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute server shutdown fallback: %v", err)
	}
	if got := out.String(); got != "shutdown requested\n" {
		t.Fatalf("output = %q, want shutdown requested", got)
	}
}

func TestLocalServerEnvIncludesSupportedServerConfig(t *testing.T) {
	t.Setenv("DISCOBOX_DATA_DIR", "/tmp/discobox-data")
	t.Setenv("DISCOBOX_TOKEN", "client-token")
	t.Setenv("DISCOBOX_ENCRYPTION_PREVIOUS", "local")
	t.Setenv("DISCOBOX_ENCRYPTION_VAULTTRANSIT_ADDRESS", "https://vault.example")

	env := localServerEnv("unix:///tmp/discobox/server.sock")
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{
		"\nDISCOBOX_SERVER_LISTEN=unix:///tmp/discobox/server.sock\n",
		"\nDISCOBOX_SERVER=unix:///tmp/discobox/server.sock\n",
		"\nDISCOBOX_DATA_DIR=/tmp/discobox-data\n",
		"\nDISCOBOX_ENCRYPTION_PREVIOUS=local\n",
		"\nDISCOBOX_ENCRYPTION_VAULTTRANSIT_ADDRESS=https://vault.example\n",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("localServerEnv() missing %q in %q", want, joined)
		}
	}
	if strings.Contains(joined, "\nDISCOBOX_TOKEN=client-token\n") {
		t.Fatalf("localServerEnv() included client token")
	}
	// A server the CLI launches for itself opens no TCP port on the user's
	// machine; HTTP is something an operator asks for explicitly.
	if strings.Contains(joined, "\nDISCOBOX_SERVER_LISTEN=http://") {
		t.Fatalf("localServerEnv() configured an HTTP listener in %q", joined)
	}
}

// The server reads its configuration file and resolves its default directories
// from these, and a systemd user unit does not inherit them from the shell, so
// an autolaunch that left them out would start a server configured differently
// from one the same shell runs with `admin server`.
func TestLocalServerEnvForwardsConfigFileAndXDGDirs(t *testing.T) {
	want := map[string]string{
		// Already absolute on whatever this runs on, so it is forwarded as it
		// is; a Unix-shaped literal is not absolute on Windows.
		ServerConfigFileEnv: filepath.Join(t.TempDir(), "server.yaml"),
		"XDG_CACHE_HOME":    "/tmp/xdg-cache",
		"XDG_CONFIG_HOME":   "/tmp/xdg-config",
		"XDG_DATA_HOME":     "/tmp/xdg-data",
		"XDG_STATE_HOME":    "/tmp/xdg-state",
	}
	for key, value := range want {
		t.Setenv(key, value)
	}

	env := localServerEnv("unix:///tmp/discobox/server.sock")
	for key, value := range want {
		if !slices.Contains(env, key+"="+value) {
			t.Errorf("localServerEnv() missing %s=%s in %q", key, value, env)
		}
	}
}

// An autolaunched server exports telemetry where, and as, the shell's
// OpenTelemetry variables say: the exporter switch alone would send to the
// SDK's default collector with its default sampler.
func TestLocalServerEnvForwardsOpenTelemetryVariables(t *testing.T) {
	want := map[string]string{
		"OTEL_TRACES_EXPORTER":        "otlp",
		"OTEL_METRICS_EXPORTER":       "otlp",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://otel-collector:4318",
		"OTEL_TRACES_SAMPLER":         "parentbased_traceidratio",
		"OTEL_TRACES_SAMPLER_ARG":     "0.1",
		"OTEL_RESOURCE_ATTRIBUTES":    "deployment.environment=staging",
		"OTEL_LOGS_EXPORTER":          "otlp",
		// Not an OTEL_ variable, but it says where the logs that
		// OTEL_LOGS_EXPORTER exports go, so it travels with them.
		"DISCOBOX_LOG_OUTPUT": "otlp",
	}
	for key, value := range want {
		t.Setenv(key, value)
	}

	env := localServerEnv("unix:///tmp/discobox/server.sock")
	for key, value := range want {
		if !slices.Contains(env, key+"="+value) {
			t.Errorf("localServerEnv() missing %s=%s in %q", key, value, env)
		}
	}
}

// Set empty, DISCOBOX_CONFIG_FILE means read no file, which is not the same as
// unset, so an empty value is forwarded as it is.
func TestLocalServerEnvForwardsEmptyConfigFile(t *testing.T) {
	t.Setenv(ServerConfigFileEnv, "")

	env := localServerEnv("unix:///tmp/discobox/server.sock")
	if !slices.Contains(env, ServerConfigFileEnv+"=") {
		t.Fatalf("localServerEnv() dropped an empty %s in %q", ServerConfigFileEnv, env)
	}
}

// A systemd user unit starts in the home directory, so a relative path would
// name a different file there than it does in the shell that set it.
func TestLocalServerEnvMakesConfigFileAbsolute(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv(ServerConfigFileEnv, "mine.yaml")
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	env := localServerEnv("unix:///tmp/discobox/server.sock")
	if want := ServerConfigFileEnv + "=" + filepath.Join(wd, "mine.yaml"); !slices.Contains(env, want) {
		t.Fatalf("localServerEnv() missing %q in %q", want, env)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func testSandboxJSON(id, name, createdAt, updatedAt string) string {
	return `{"id":"` + id + `","projectId":"project-1","createdByUserId":"user-1","displayName":"` + name + `","config":{"name":"` + name + `","image":""},"runtime":{"state":"ready","runtimeState":"running","desiredState":"present","displayState":"running","generation":1,"observedGeneration":1},"createdAt":"` + createdAt + `","updatedAt":"` + updatedAt + `"}`
}

// Bare `discobox` opens the launcher at a terminal and prints its help anywhere
// else: a full-screen window is not an answer to a program that expected
// output. Here the streams are buffers, which is the "anywhere else" case.
func TestBareCommandPrintsHelpWithoutATerminal(t *testing.T) {
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetArgs(nil)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(out.String(), "Basic commands:") {
		t.Fatalf("want the help, got:\n%s", out.String())
	}
	// And nothing tried to reach a server on the way there. A dial from here
	// would have failed, so it is the failure that is looked for: matching the
	// bare word "connect" also matched any command whose one-line description
	// mentions a connection, which the help is a list of.
	for _, dialed := range []string{"connection refused", "no such file or directory", "dial "} {
		if strings.Contains(out.String(), dialed) {
			t.Fatalf("the help path should not have talked to anything (%q):\n%s", dialed, out.String())
		}
	}
}

// The flags in front of a command reach it even when the command parses no
// flags of its own. `cp` and `tools ssh` hand their arguments to scp and ssh
// untouched, so they are exactly the commands that cannot pick a global flag
// out of what they were given; before the root parsed them itself,
// `discobox --server ... cp` ignored the endpoint it was given and talked to
// the default one.
func TestGlobalFlagsReachCommandsThatParseNoFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		// args is the command line, with the test server's URL substituted
		// for the empty string.
		args []string
	}{
		{name: "cp", args: []string{"--server", "", "--project", "proj-x", "cp", "notes.md", "mybox:"}},
		{name: "tools ssh", args: []string{"--server", "", "--project", "proj-x", "tools", "ssh", "mybox"}},
		// A flag that takes no value must not swallow the command name as
		// one. Which flags those are is read off the root's own set before
		// anything has parsed a flag, so this covers a command that parses
		// its flags in the ordinary way too: swallowed, nothing would name a
		// command and the root would refuse the word rather than run it.
		{name: "valueless flag last", args: []string{"--server", "", "--project", "proj-x", "--debug", "ls"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked string
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				// A listing this answer does not decode as asks /healthz
				// whether the server is newer than the CLI; that is not the
				// request under test.
				if r.URL.Path != "/healthz" {
					asked = r.URL.Path
				}
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				_, _ = w.Write([]byte(`{"items":[]}`))
			}))
			t.Cleanup(server.Close)

			args := slices.Clone(tc.args)
			args[slices.Index(args, "")] = server.URL
			cmd := NewRootCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetArgs(args)

			// The command itself has nothing to copy to and no discobox to
			// reach, so it fails after it has asked; what is under test is
			// which server it asked, and for whose project.
			_ = cmd.Execute()
			if want := "/projects/proj-x/sandboxes"; asked != want {
				t.Fatalf("asked %q, want %q; output:\n%s", asked, want, out.String())
			}
		})
	}
}

// A word after the bare command is a subcommand, not a prompt: a prompt goes
// after new. Nothing can tell a misspelled subcommand from the first word of a prompt
// — a prompt is words — so the two are not asked to share a spelling, and a
// misspelling says what it was near instead of quietly costing a discobox.
func TestBareWordsAreNotAPrompt(t *testing.T) {
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetArgs([]string{"lst"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("`discobox lst` was accepted, output:\n%s", out.String())
	}
	if !strings.Contains(err.Error(), `unknown command "lst"`) {
		t.Fatalf("error = %q, want it to name the unknown command", err)
	}
	// And it says what the word was near, which is the whole reason a typo is
	// worth reporting rather than running.
	if !strings.Contains(err.Error(), "ls") {
		t.Fatalf("error = %q, want a suggestion", err)
	}
	// Nothing reached a server on the way to saying so.
	if strings.Contains(out.String(), "connect") {
		t.Fatalf("the unknown-command path talked to something:\n%s", out.String())
	}
}

// A `--` does not smuggle a prompt past that. It is the likeliest way to
// mistype this, since `run --` is what run's own help teaches with the command
// name left out.
//
// The words after a `--` are the ones nothing else catches. Cobra's scan for
// the command name does not stop there — it reads `--` as a flag awaiting a
// value, takes the word after it as that value, and keeps looking — so a word
// further along that happens to name a command is dispatched to, and only
// refuseRootOnlyArguments notices. The table carries a prompt of each shape for
// that reason: one whose words name nothing, ones that reach `run` and `push`
// in the middle of a sentence (with a global flag in front, for the second), and one that reaches a command by an alias —
// the spelling most likely to read as an ordinary word.
//
// What the refusal says back is the sentence, put together again from the two
// halves the command name was found between, so it is a line to paste rather
// than a line to retype.
func TestBareWordsAfterADashDashAreRefused(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		prompt string
	}{
		{args: []string{"--", "fix", "the", "failing", "tests"}, prompt: "fix the failing tests"},
		{args: []string{"--", "please", "run", "the", "tests"}, prompt: "please run the tests"},
		{args: []string{"--debug", "--", "update", "push", "docs"}, prompt: "update push docs"},
		{args: []string{"--", "rewrite", "r", "harness"}, prompt: "rewrite r harness"},
	} {
		args := tc.args
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs(args)

		err := cmd.Execute()
		if err == nil {
			t.Fatalf("`discobox %s` was accepted, output:\n%s", strings.Join(args, " "), out.String())
		}
		// And it says what to type instead, since the words were a prompt —
		// with the words themselves, as they were typed.
		if !strings.Contains(err.Error(), "discobox run . ") {
			t.Fatalf("error = %q, want it to name discobox run", err)
		}
		if !strings.Contains(err.Error(), tc.prompt) {
			t.Fatalf("error = %q, want it to quote %q", err, tc.prompt)
		}
		// Nothing was created on the way to refusing.
		if strings.Contains(out.String(), "preparing source") {
			t.Fatalf("`discobox %s` started a create:\n%s", strings.Join(args, " "), out.String())
		}
	}
}

// The bare command takes none of run's flags, wherever they are written: only
// `discobox run` makes a discobox (ADR 26-09-25-027). In front of a subcommand
// they are unknown to the root that parses them, so they fail as loudly as they
// would anywhere else rather than being dropped on the way to that subcommand.
func TestRunFlagsAtTheRootAreUnknown(t *testing.T) {
	for _, tc := range []struct {
		args []string
		flag string
	}{
		{args: []string{"-p", "fix the failing tests"}, flag: "-p"},
		{args: []string{"-H", "codex", "-d"}, flag: "-H"},
		{args: []string{"--detach"}, flag: "--detach"},
		{args: []string{"-p", "fix the failing tests", "ls"}, flag: "-p"},
		{args: []string{"-p", "fix the failing tests", "run"}, flag: "-p"},
		{args: []string{"-H", "codex", "tools", "ssh", "mybox"}, flag: "-H"},
		{args: []string{"--detach", "ls"}, flag: "--detach"},
	} {
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs(tc.args)

		found, err := cmd.ExecuteC()
		if err == nil {
			t.Fatalf("`discobox %s` was accepted, output:\n%s", strings.Join(tc.args, " "), out.String())
		}
		if !strings.Contains(err.Error(), "unknown") || !strings.Contains(err.Error(), strings.TrimLeft(tc.flag, "-")) {
			t.Fatalf("error = %q, want it to call %s unknown", err, tc.flag)
		}
		// And it says where the flag went, since `discobox -p` is what the
		// bare command used to take.
		if hinted := withRunFlagHint(found, err); !strings.Contains(hinted.Error(), "discobox run "+tc.flag) {
			t.Fatalf("error = %q, want it to point at discobox run %s", hinted, tc.flag)
		}
		if strings.Contains(out.String(), "preparing source") {
			t.Fatalf("`discobox %s` started a create:\n%s", strings.Join(tc.args, " "), out.String())
		}
	}
}

// -p is run's prompt as one argument, however many words it holds.
func TestPromptFlagIsOneArgument(t *testing.T) {
	serveSSHSync := preparePromptCreateSSHSync(t)
	repo := newRunSourceTestRepo(t)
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
		_, _ = w.Write([]byte(`{"id":"sbx_prompted","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "-d", repo + "@HEAD", "-p", "version bump the go modules"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	config := posted["config"].(map[string]any)
	prompt, ok := config["prompt"].([]any)
	// One argument, as it was given: -p does not split what the caller quoted.
	if !ok || len(prompt) != 1 || prompt[0] != "version bump the go modules" {
		t.Fatalf("prompt = %#v, want it as one argument", config["prompt"])
	}
}

// `discobox version` prints what `discobox --version` prints: anything driving
// the CLI without reading its help reaches for both spellings, and one of them
// answering "unknown command" is not worth the tidiness of having only one.
//
// Both name this client's version and the server's. A server that does not
// answer is "unavailable" and the command still succeeds — and it is never
// started to answer, even where every other command would start one.
func TestBareVersionWordPrintsTheVersion(t *testing.T) {
	// Nothing listens here, and --auto-start-server=true has any command that
	// autolaunches start a server on it.
	noServer := "unix://" + filepath.Join(t.TempDir(), "server.sock")
	autolaunched := func(app *App) bool {
		// An invocation gets one autolaunch, guarded by this Once. If the
		// version path had asked for one, the Once would be spent and this
		// would not run — which is the only way to tell "never tried" from
		// "tried and could not resolve a server", since both print the same
		// line.
		spent := true
		app.autoLaunchOnce.Do(func() { spent = false })
		return spent
	}
	run := func(env map[string]string, args ...string) string {
		t.Helper()
		for name, value := range env {
			t.Setenv(name, value)
		}
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"--server", noServer, "--auto-start-server=true"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute %v: %v", args, err)
		}
		return out.String()
	}

	want := "client version " + version.String() + "\nserver version unavailable\n"
	for _, args := range [][]string{{"version"}, {"--version"}, {"-v"}} {
		if got := run(nil, args...); got != want {
			t.Fatalf("%v printed %q, want %q", args, got, want)
		}
	}
	// And the line is not the proof: an autolaunch that failed to resolve a
	// server binary would print "unavailable" too. The path is the proof.
	for _, args := range [][]string{{"version"}, {"--version"}} {
		cmd, app := newRootCommand(true)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"--server", noServer, "--auto-start-server=true"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute %v: %v", args, err)
		}
		if autolaunched(app) {
			t.Fatalf("%v spent this invocation's autolaunch, so it tried to start a server", args)
		}
	}
	// Neither spelling needs a working environment: what somebody diagnosing a
	// broken one asks first is what they are running.
	for _, args := range [][]string{{"version"}, {"--version"}} {
		if broken := run(map[string]string{keys.LeaderEnv: "not-a-key"}, args...); broken != want {
			t.Fatalf("with an unparseable leader %v printed %q, want %q", args, broken, want)
		}
	}
	// And the help lists both: a spelling that works is one it shows.
	help := run(nil, "--help")
	if !strings.Contains(help, "\n  version") {
		t.Fatalf("the version word should be listed as a command:\n%s", help)
	}
	if !strings.Contains(help, "--version") {
		t.Fatalf("the help should document --version:\n%s", help)
	}
}

// A server that answers says which version it is, from its health endpoint:
// the one request every server answers — still starting, or without a token.
func TestVersionReportsTheServerVersion(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != health.Path {
			t.Errorf("version requested %s, want only %s", r.URL.Path, health.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"starting","phase":"migrating the database","version":"v9.8.7"}`))
	}))
	t.Cleanup(server.Close)

	for _, args := range [][]string{{"version"}, {"--version"}} {
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"--server", server.URL}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute %v: %v", args, err)
		}
		if want := "client version " + version.String() + "\nserver version v9.8.7\n"; out.String() != want {
			t.Fatalf("%v printed %q, want %q", args, out.String(), want)
		}
	}
}

// Under -o json, version writes the client and server versions as JSON, not
// the "client version …" lines.
func TestVersionWritesJSONUnderOutputJSON(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("client-only version contacted the server")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "-o", "json", "version", "--client"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out.Bytes()) {
		t.Fatalf("stdout under -o json is not JSON: %q", out.String())
	}
	if !strings.Contains(out.String(), version.String()) {
		t.Fatalf("stdout = %q, want it to name client version %s", out.String(), version.String())
	}
}

// Under -o json, version names the server's version beside the client's, and
// a server that does not answer is null rather than the text's "unavailable",
// which no script should mistake for a version.
func TestVersionWritesServerVersionUnderOutputJSON(t *testing.T) {
	answering := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","version":"v9.8.7"}`))
	}))
	t.Cleanup(answering.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	goneURL := gone.URL
	gone.Close()

	for _, tc := range []struct {
		server string
		want   map[string]any
	}{
		{answering.URL, map[string]any{"client": version.String(), "server": "v9.8.7"}},
		{goneURL, map[string]any{"client": version.String(), "server": nil}},
	} {
		cmd := NewRootCommand()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs([]string{"--server", tc.server, "-o", "json", "version"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute version against %s: %v\n%s", tc.server, err, errOut.String())
		}
		var got map[string]any
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("stdout under -o json is not JSON: %v\n%q", err, out.String())
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("version against %s = %v, want %v", tc.server, got, tc.want)
		}
	}
}

// Only the bare word is the version. `discobox version bump the go modules` is
// not a prompt and not a version either — it is words after a command that
// takes none, which is what it says.
func TestVersionFollowedByWordsIsAnError(t *testing.T) {
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetArgs([]string{"version", "bump", "the", "go", "modules"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("`discobox version bump ...` was accepted, output:\n%s", out.String())
	}
	if !strings.Contains(err.Error(), `unknown command "bump"`) {
		t.Fatalf("error = %q, want it to name the extra word", err)
	}
}

// run's help names every spelling it answers to: they are meant to be seen,
// so somebody who typed new or create learns which command they reached.
func TestRunHelpListsEverySpelling(t *testing.T) {
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"new", "--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute new --help: %v", err)
	}
	if !strings.Contains(out.String(), "Aliases:\n  run, new, create, r, n\n") {
		t.Fatalf("new --help does not list run's spellings:\n%s", out.String())
	}
}

// A secret is named the way it is shown: by its name, which is what an agent
// or a person reaches for. A name two secrets share is refused, naming both,
// rather than answered with one of them.
func TestASecretIsNamedByItsName(t *testing.T) {
	const requestID = "request-1"
	var approved map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/secret-requests/"+requestID+"/approve":
			approved = nil
			if err := json.NewDecoder(r.Body).Decode(&approved); err != nil {
				t.Fatalf("decode approve body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"` + requestID + `","projectId":"project-1","requestedBy":"user-1","status":"approved","createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/"+requestID:
			_, _ = w.Write([]byte(pendingRequestJSON(requestID, "use")))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-bindings":
			_, _ = w.Write([]byte(`{"secretBindings":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets":
			_, _ = w.Write([]byte(`{"secrets":[` +
				`{"id":"sec_1github","projectId":"project-1","name":"github","type":"token","maxBindingTTLSeconds":3600,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"},` +
				`{"id":"sec_2twin","projectId":"project-1","name":"twin","type":"token","maxBindingTTLSeconds":3600,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"},` +
				`{"id":"sec_3twin","projectId":"project-1","name":"twin","type":"token","maxBindingTTLSeconds":3600,"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}]}`))
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	approve := func(secret string) error {
		cmd := NewRootCommand()
		cmd.SetOut(new(bytes.Buffer))
		cmd.SetErr(new(bytes.Buffer))
		cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "secret", "request", "approve", requestID, "--secret", secret, "--for", "600"})
		return cmd.Execute()
	}

	if err := approve("github"); err != nil {
		t.Fatalf("approve by name: %v", err)
	}
	if approved["secretId"] != "sec_1github" {
		t.Fatalf("approve body = %#v, want the named secret's ID", approved)
	}
	if err := approve("sec_1"); err != nil || approved["secretId"] != "sec_1github" {
		t.Fatalf("approve by short ID = %v, body %#v; want it still resolved", err, approved)
	}
	err := approve("twin")
	if err == nil || !strings.Contains(err.Error(), "sec_2twin") || !strings.Contains(err.Error(), "sec_3twin") {
		t.Fatalf("approve by a shared name = %v, want it refused naming both", err)
	}
}

// A flag that is nobody's gets cobra's answer and nothing more: pointing it at
// new would send somebody to a command that does not know it either. Nor does
// one of run's flags written after another command: cobra reports the root for
// that failure too, but nobody writing `discobox tools -H ...` was trying to
// make a discobox.
func TestUnknownFlagsThatAreNotABareRunAreNotPointedAtNew(t *testing.T) {
	for _, args := range [][]string{
		{"--no-such-flag"},
		{"tools", "-H", "codex", "ssh", "mybox"},
		{"admin", "--prompt", "x", "server", "status"},
	} {
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs(args)

		found, err := cmd.ExecuteC()
		if err == nil {
			t.Fatalf("`discobox %s` was accepted", strings.Join(args, " "))
		}
		if hinted := withRunFlagHint(found, err); hinted.Error() != err.Error() {
			t.Fatalf("`discobox %s`: error = %q, want cobra's own %q", strings.Join(args, " "), hinted, err)
		}
	}
}

// -C and --clone named the source until it became run's first argument
// (ADR 26-10-23-600 §3). Written anywhere, they fail with the form that
// replaced them rather than with pflag's bare "unknown flag".
func TestTheRemovedCloneFlagSaysWhereTheSourceWent(t *testing.T) {
	for _, args := range [][]string{
		{"-C", "../api", "run", "x"},
		{"--clone", "../api", "ls"},
		{"run", "-C", "../api", "x"},
		{"run", "--clone=../api", "x"},
	} {
		cmd := NewRootCommand()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs(args)
		found, err := cmd.ExecuteC()
		if err == nil {
			t.Fatalf("`discobox %s` was accepted", strings.Join(args, " "))
		}
		if hinted := withRemovedCloneHint(found, err); !strings.Contains(hinted.Error(), "the source is run's first argument, discobox run DIR [PROMPT...]") {
			t.Fatalf("`discobox %s`: error = %q, want it to say where the source went", strings.Join(args, " "), hinted)
		}
	}
	// Any other unknown flag is left as it is.
	cmd := NewRootCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"ls", "--nope"})
	found, err := cmd.ExecuteC()
	if hinted := withRemovedCloneHint(found, err); err == nil || hinted.Error() != err.Error() {
		t.Fatalf("an unrelated unknown flag was hinted at: %v", hinted)
	}
}

func TestDebugNeverReadsLentGitCredentials(t *testing.T) {
	var log bytes.Buffer
	const body = `{"username":"reader","password":"never-log-this"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://server/projects/p/sandboxes/s/sources/primary/pull", strings.NewReader(body))
	original := req.Body
	got, err := logRequestBody(&log, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Body != original || strings.Contains(log.String(), "never-log-this") || strings.Contains(log.String(), "reader") {
		t.Fatal("debug read or rendered a lent credential")
	}
	sent, err := io.ReadAll(got.Body)
	if err != nil || string(sent) != body {
		t.Fatalf("redaction changed request body: %v", err)
	}
}

// pendingRequestJSON is a pending request with the parts named, as the
// server answers a get of it.
func pendingRequestJSON(id string, parts ...string) string {
	var fields []string
	for _, part := range parts {
		fields = append(fields, `"`+part+`":{"routes":[{"hosts":["api.github.com"]}]}`)
	}
	extra := ""
	if len(fields) > 0 {
		extra = strings.Join(fields, ",") + ","
	}
	return `{"id":"` + id + `","projectId":"project-1","requestedBy":"agent:sbx-1","sandboxId":"sbx-1","status":"pending","envName":"GH_TOKEN",` + extra + `"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`
}

// namedRequestJSON is pendingRequestJSON for a request that names the
// credential it asks for, the project secret approve answers it with.
func namedRequestJSON(id, name string, parts ...string) string {
	return strings.Replace(pendingRequestJSON(id, parts...), `"envName"`, `"name":"`+name+`","envName"`, 1)
}

// serveApproveSecretReads answers the reads approve makes before it sends,
// when the request names its secret: the project's secrets, github alone as
// sec_1github, and the asking discobox's bindings of it, none. It reports
// whether r was one of them.
func serveApproveSecretReads(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"secrets":[` + bindTestSecretJSON + `]}`))
	case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-bindings":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"secretBindings":[]}`))
	default:
		return false
	}
	return true
}

// usePart is the use part's decision in an approve body.
func usePart(body map[string]any) map[string]any {
	part, _ := body["use"].(map[string]any)
	return part
}

func TestClientVersionDoesNotContactServer(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("client-only version contacted the server")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--server", server.URL, "version", "--client"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if want := "client version " + version.String() + "\n"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

// Empty explicit fields must survive systemd autolaunch too; omission could
// expose a YAML default or enable nested bootstrap instead of explicit direct.
func TestLocalServerEnvForwardsPoolOutboundConfiguration(t *testing.T) {
	trust := t.TempDir()
	want := map[string]string{
		"DISCOBOX_POOLS_PROXY_MODE":     "explicit",
		"DISCOBOX_POOLS_PROXY_HTTP":     "http://proxy.example:3128",
		"DISCOBOX_POOLS_PROXY_HTTPS":    "",
		"DISCOBOX_POOLS_PROXY_NO_PROXY": ".internal.example",
		"DISCOBOX_POOLS_PROXY_CA_FILE":  "",
		"HTTP_PROXY":                    "http://server-proxy.example:3128",
		"http_proxy":                    "",
		"HTTPS_PROXY":                   "",
		"https_proxy":                   "http://lower-proxy.example:3129",
		"ALL_PROXY":                     "http://fallback.example:3128",
		"all_proxy":                     "",
		"NO_PROXY":                      "server.example",
		"no_proxy":                      "",
		"SSL_CERT_FILE":                 filepath.Join(trust, "roots.pem"),
		"SSL_CERT_DIR":                  filepath.Join(trust, "roots"),
	}
	// Windows environment names are case-insensitive: distinct upper/lower
	// values cannot coexist. Resolver case precedence has a platform-neutral
	// lookup test; here exercise the OS's actual setting semantics.
	if runtime.GOOS == "windows" {
		for key := range want {
			if key != strings.ToUpper(key) {
				delete(want, key)
			}
		}
	}
	for key, value := range want {
		t.Setenv(key, value)
	}
	env := localServerEnv("unix:///tmp/discobox/server.sock")
	for key, value := range want {
		if !slices.Contains(env, key+"="+value) {
			t.Errorf("localServerEnv dropped %s", key)
		}
	}
	t.Setenv("DISCOBOX_POOLS_PROXY_CA_FILE", "roots.pem")
	absolute, err := filepath.Abs("roots.pem")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(localServerEnv("unix:///tmp/discobox/server.sock"), "DISCOBOX_POOLS_PROXY_CA_FILE="+absolute) {
		t.Fatal("autolaunched server received a relative trust path")
	}
}

func TestLocalServerEnvNormalizesInheritedTrustPaths(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "roots.pem")
	t.Setenv("SSL_CERT_DIR", "roots"+string(os.PathListSeparator)+"other-roots")
	file, err := filepath.Abs("roots.pem")
	if err != nil {
		t.Fatal(err)
	}
	first, err := filepath.Abs("roots")
	if err != nil {
		t.Fatal(err)
	}
	second, err := filepath.Abs("other-roots")
	if err != nil {
		t.Fatal(err)
	}
	env := localServerEnv("unix:///tmp/discobox/server.sock")
	for _, want := range []string{"SSL_CERT_FILE=" + file, "SSL_CERT_DIR=" + first + string(os.PathListSeparator) + second} {
		if !slices.Contains(env, want) {
			t.Errorf("missing normalized trust setting %q", want)
		}
	}
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("SSL_CERT_DIR", "")
	env = localServerEnv("unix:///tmp/discobox/server.sock")
	if !slices.Contains(env, "SSL_CERT_FILE=") || !slices.Contains(env, "SSL_CERT_DIR=") {
		t.Fatal("empty trust settings were dropped")
	}
}

// A running box whose async feature ended failed still counts as ready, so
// nothing else marks it: ls names the failed feature in its ERROR column.
func TestWriteSandboxesTableNamesAFailedFeature(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	sb := provisioningSandbox(apiclientgen.SandboxRuntimeRuntimeStateRunning,
		`{"state":"failed","ready":true,"features":{"node":{"state":"ready"},"rust":{"state":"failed","error":"step rustup failed: exit status 56"}}}`)
	sb.ID = "sandbox-1"
	sb.Config = apimodel.SandboxConfig{Name: "alpha"}
	sb.Runtime.DisplayState = apiclientgen.NewOptSandboxRuntimeDisplayState("running")
	if err := app.writeSandboxes(cmd, []apimodel.Sandbox{sb}, nil, false); err != nil {
		t.Fatalf("writeSandboxes: %v", err)
	}
	if want := "rust failed to provision"; !strings.Contains(out.String(), want) {
		t.Fatalf("sandboxes output = %q, want %q", out.String(), want)
	}
}
