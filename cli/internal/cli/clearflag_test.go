package cli

import (
	"bytes"
	"maps"
	"slices"
	"strings"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

func updateTestConfig() *apimodel.HarnessConfig {
	return &apimodel.HarnessConfig{
		ID: "hc_1", Name: "Claude", Revision: apiclientgen.NewOptInt64(3),
		Files: apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{
			{Path: ".claude.json", Content: "{}", CreateOnly: apiclientgen.NewOptBool(true)},
			{Path: ".claude/settings.json", Content: "{}"},
		}),
		FileOverrides: apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{
			{Path: ".config/a.txt", Content: "a"},
			{Path: ".config/b.txt", Content: "b"},
		}),
		Env:          apiclientgen.NewOptNilHarnessConfigEnv(apiclientgen.HarnessConfigEnv{"EDITOR": "vi"}),
		EnvOverrides: apiclientgen.NewOptNilHarnessConfigEnvOverrides(apiclientgen.HarnessConfigEnvOverrides{"A": "a", "B": "b"}),
	}
}

func parsedUpdateBody(t *testing.T, args ...string) (*apimodel.UpdateHarnessConfigBody, error) {
	t.Helper()
	cmd := (&App{}).newHarnessUpdateCommand()
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}
	var opts harnessUpdateOptions
	opts.files, _ = cmd.Flags().GetStringArray("file")
	opts.createOnlyFile, _ = cmd.Flags().GetStringArray("create-only-file")
	opts.removeFiles, _ = cmd.Flags().GetStringArray("remove-file")
	opts.env, _ = cmd.Flags().GetStringArray("env")
	opts.removeEnv, _ = cmd.Flags().GetStringArray("remove-env")
	return updateHarnessBody(cmd, opts, updateTestConfig())
}

func sentOverrides(t *testing.T, body *apimodel.UpdateHarnessConfigBody) []string {
	t.Helper()
	files, sent := body.FileOverrides.Get()
	if !sent {
		return nil
	}
	out := []string{}
	for _, f := range files {
		entry := f.Path + "=" + f.Content
		if f.CreateOnly.Or(false) {
			entry += " (create-only)"
		}
		out = append(out, entry)
	}
	return out
}

// --clear-file sends an empty set of a person's files, which is what empties
// it; leaving both flags out sends none. The bundle's files are never sent.
func TestHarnessUpdateClearFileSendsAnEmptyList(t *testing.T) {
	for _, tc := range []struct {
		args []string
		sent bool
	}{
		{args: nil, sent: false},
		{args: []string{"--clear-file"}, sent: true},
	} {
		body, err := parsedUpdateBody(t, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		files, sent := body.FileOverrides.Get()
		if sent != tc.sent || len(files) != 0 {
			t.Fatalf("%v: files = %v sent %v, want sent %v and empty", tc.args, files, sent, tc.sent)
		}
		if body.Revision != 3 {
			t.Fatalf("revision = %d, want the one read", body.Revision)
		}
	}
}

// --file adds or replaces one path in a person's set and keeps every other
// (#524); --remove-file takes one out.
func TestHarnessUpdateFileChangesOnlyThePathsItNames(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--file", ".config/x.txt=x"}, ".config/a.txt=a|.config/b.txt=b|.config/x.txt=x"},
		{[]string{"--file", ".config/a.txt=new"}, ".config/a.txt=new|.config/b.txt=b"},
		{[]string{"--file", ".claude.json={}", "--create-only-file", ".claude.json"}, ".config/a.txt=a|.config/b.txt=b|.claude.json={} (create-only)"},
		{[]string{"--remove-file", ".config/a.txt"}, ".config/b.txt=b"},
		{[]string{"--remove-file", ".config/a.txt", "--file", ".config/c.txt=c"}, ".config/b.txt=b|.config/c.txt=c"},
	} {
		body, err := parsedUpdateBody(t, tc.args...)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got := strings.Join(sentOverrides(t, body), "|"); got != tc.want {
			t.Fatalf("%v: sent %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestHarnessUpdateRefusesARemovalItCannotMake(t *testing.T) {
	for _, args := range [][]string{
		{"--remove-file", ".claude.json"},
		{"--remove-file", ".config/a.txt", "--file", ".config/a.txt=again"},
		{"--clear-file", "--remove-file", ".config/a.txt"},
	} {
		if _, err := parsedUpdateBody(t, args...); err == nil {
			t.Fatalf("%v: want refused", args)
		}
	}
}

// harnesses get lists each path once with the set it comes from, the one an
// override hides, and a saved path escaped: a discobox's saved harness change
// wrote it.
func TestWriteHarnessListsEachFileWithItsSource(t *testing.T) {
	cfg := updateTestConfig()
	cfg.FileOverrides = apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{
		{Path: ".claude/settings.json", Content: "mine"},
		{Path: ".config/x.txt", Content: "x"},
	})
	cfg.ConfiguredFiles = apiclientgen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{
		{Path: ".claude/settings.json", Content: "configured"},
		{Path: "evil\x1b]0;pwned\x07", Content: "x"},
	})
	cmd := (&App{}).newHarnessUpdateCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := (&App{}).writeHarness(cmd, cfg); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Contains(got, "\x1b") {
		t.Fatalf("output carries a raw escape:\n%q", got)
	}
	var rows []string
	for _, line := range strings.Split(got, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && strings.HasPrefix(fields[0], ".") {
			rows = append(rows, strings.Join(fields, " "))
		}
	}
	want := []string{
		".claude/settings.json yours (over saved) no",
		".config/x.txt yours no",
		".claude.json bundle yes",
	}
	if strings.Join(rows, "|") != strings.Join(want, "|") {
		t.Fatalf("file rows = %q, want %q\n%s", rows, want, got)
	}
}

func sentEnv(body *apimodel.UpdateHarnessConfigBody) (string, bool) {
	env, sent := body.EnvOverrides.Get()
	if !sent {
		return "", false
	}
	out := []string{}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		out = append(out, name+"="+env[name])
	}
	return strings.Join(out, "|"), true
}

// --env sets one variable in a person's environment and keeps every other;
// --remove-env takes one out and --clear-env empties it. Leaving all three
// out sends none, and the bundle's env is never sent.
func TestHarnessUpdateEnvChangesOnlyTheNamesItNames(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
		sent bool
	}{
		{nil, "", false},
		{[]string{"--file", ".config/x.txt=x"}, "", false},
		{[]string{"--env", "C=c"}, "A=a|B=b|C=c", true},
		{[]string{"--env", "A=new"}, "A=new|B=b", true},
		{[]string{"--env", "EMPTY="}, "A=a|B=b|EMPTY=", true},
		{[]string{"--env", "URL=https://x.test/?a=b"}, "A=a|B=b|URL=https://x.test/?a=b", true},
		{[]string{"--remove-env", "A"}, "B=b", true},
		{[]string{"--remove-env", "A", "--env", "C=c"}, "B=b|C=c", true},
		{[]string{"--clear-env"}, "", true},
		{[]string{"-e", "C=c"}, "A=a|B=b|C=c", true},
		{[]string{"--env", "GITHUB_TOKEN!=not-a-secret"}, "A=a|B=b|GITHUB_TOKEN=not-a-secret", true},
	} {
		body, err := parsedUpdateBody(t, tc.args...)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		got, sent := sentEnv(body)
		if got != tc.want || sent != tc.sent {
			t.Fatalf("%v: sent %q (%v), want %q (%v)", tc.args, got, sent, tc.want, tc.sent)
		}
	}
	// --env and --file change both sets in one update.
	body, err := parsedUpdateBody(t, "--env", "C=c", "--clear-file")
	if err != nil {
		t.Fatal(err)
	}
	if files, sent := body.FileOverrides.Get(); !sent || len(files) != 0 {
		t.Fatalf("files = %v (%v), want an empty set sent beside the env", files, sent)
	}
	if got, _ := sentEnv(body); got != "A=a|B=b|C=c" {
		t.Fatalf("env = %q, want the env change beside --clear-file", got)
	}
}

func TestHarnessUpdateRefusesAnEnvChangeItCannotMake(t *testing.T) {
	for _, args := range [][]string{
		{"--env", "NOVALUE"},
		{"--env", "HOME"},
		{"--env", "=x"},
		{"--env", "!=x"},
		{"--env", "GITHUB_TOKEN=ghp_x"},
		{"--env", "my_api_key=x"},
		{"--env", "DB_PASSWORD=x"},
		{"--remove-env", "EDITOR"},
		{"--remove-env", "A", "--env", "A=again"},
		{"--clear-env", "--remove-env", "A"},
	} {
		if _, err := parsedUpdateBody(t, args...); err == nil {
			t.Fatalf("%v: want refused", args)
		}
	}
}

// harnesses get lists the environment a new discobox gets, each name once
// with where it comes from, escaped.
func TestWriteHarnessListsEachEnvironmentVariableWithItsSource(t *testing.T) {
	cfg := updateTestConfig()
	cfg.Env = apiclientgen.NewOptNilHarnessConfigEnv(apiclientgen.HarnessConfigEnv{"EDITOR": "vi", "PAGER": "less"})
	cfg.EnvOverrides = apiclientgen.NewOptNilHarnessConfigEnvOverrides(apiclientgen.HarnessConfigEnvOverrides{"EDITOR": "nano", "MINE": "x\x1b]0;pwned\x07"})
	cmd := (&App{}).newHarnessUpdateCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := (&App{}).writeHarness(cmd, cfg); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Contains(got, "\x1b") {
		t.Fatalf("output carries an escape: %q", got)
	}
	for _, want := range []string{"EDITOR  nano", "yours (over bundle)", "PAGER   less", "bundle", "MINE"} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}

// A value the person set that the server holds back — at a variable the
// harness now declares for a credential, or one the discobox runs on — is
// listed as not delivered, beside the bundle's value a discobox gets instead.
func TestWriteHarnessMarksAnEnvironmentOverrideTheServerHoldsBack(t *testing.T) {
	cfg := updateTestConfig()
	cfg.Secrets = apiclientgen.NewOptNilHarnessConfigSecretArray([]apimodel.HarnessConfigSecret{{Name: "OPENAI_API_KEY"}})
	cfg.Env = apiclientgen.NewOptNilHarnessConfigEnv(apiclientgen.HarnessConfigEnv{"PATH": "/bin"})
	cfg.EnvOverrides = apiclientgen.NewOptNilHarnessConfigEnvOverrides(apiclientgen.HarnessConfigEnvOverrides{"openai_api_key_2": "x", "PATH": "/mine", "OK": "1"})
	cmd := (&App{}).newHarnessUpdateCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := (&App{}).writeHarness(cmd, cfg); err != nil {
		t.Fatal(err)
	}
	rows := map[string][]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		if fields := strings.Fields(line); len(fields) > 2 && (fields[0] == "PATH" || fields[0] == "OK" || fields[0] == "openai_api_key_2") {
			rows[fields[0]] = append(rows[fields[0]], strings.Join(fields[1:], " "))
		}
	}
	if got := rows["openai_api_key_2"]; len(got) != 1 || !strings.Contains(got[0], "not delivered") {
		t.Fatalf("openai_api_key_2 rows = %q, want one marked not delivered\n%s", got, out.String())
	}
	if got := rows["PATH"]; len(got) != 2 || !strings.Contains(got[0], "/mine yours, not delivered") || got[1] != "/bin bundle" {
		t.Fatalf("PATH rows = %q, want the held-back override then the bundle's value\n%s", got, out.String())
	}
	if got := rows["OK"]; len(got) != 1 || got[0] != "1 yours" {
		t.Fatalf("OK rows = %q, want delivered as yours", got)
	}
}
