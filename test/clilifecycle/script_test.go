package clilifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/rogpeppe/go-internal/testscript"
)

// lifecycleCommands are the commands the suite covers. testdata has a
// directory of scripts for each.
var lifecycleCommands = []string{
	"run", "ls", "exec", "stop", "start", "restart",
	"pause", "rm", "protect", "unprotect", "rename", "tag",
}

// script is one test: a testscript file, in the directory of the command it
// tests.
type script struct {
	path    string
	command string
	// name is the sentence on the file's first line, which says what the test
	// checks.
	name string
}

func loadScripts(t *testing.T) []script {
	t.Helper()
	var scripts []script
	for _, command := range lifecycleCommands {
		paths, err := filepath.Glob(filepath.Join("testdata", command, "*.txtar"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			text, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			first, _, _ := strings.Cut(string(text), "\n")
			scripts = append(scripts, script{path: path, command: command, name: strings.TrimPrefix(first, "# ")})
		}
	}
	return scripts
}

// TestScriptsAreNamedAndTagged needs no server, so it holds in every CI run
// what the live run relies on: each command has tests, each test is named by a
// sentence of its own, and each box is made with the tag its cleanup finds it
// by.
func TestScriptsAreNamedAndTagged(t *testing.T) {
	scripts := loadScripts(t)
	names := map[string]string{}
	run := regexp.MustCompile(`\bdiscobox (-\S+ (json )?)*run\b`)
	for _, s := range scripts {
		words := strings.Fields(s.name)
		if len(words) < 4 || !unicode.IsUpper([]rune(s.name)[0]) || !strings.HasSuffix(s.name, ".") {
			t.Errorf("%s: the first line must name the test in a sentence, `# Stopping a box ends it.`; got %q", s.path, s.name)
		}
		if strings.Contains(s.name, "/") {
			t.Errorf("%s: the name has a slash, which go test reads as a subtest: %q", s.path, s.name)
		}
		if other, ok := names[s.name]; ok {
			t.Errorf("%s and %s have the same name, %q", other, s.path, s.name)
		}
		names[s.name] = s.path
		text, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(text), "\n") {
			if run.MatchString(line) && !strings.HasPrefix(line, "#") && !strings.Contains(line, "--tag $TAG") {
				t.Errorf("%s:%d: a box made without `--tag $TAG` would not be deleted", s.path, i+1)
			}
		}
	}
	for _, command := range lifecycleCommands {
		if !slices.ContainsFunc(scripts, func(s script) bool { return s.command == command }) {
			t.Errorf("no test of discobox %s in testdata/%s", command, command)
		}
	}
	all, err := filepath.Glob("testdata/*/*")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(scripts) {
		t.Errorf("testdata has %d files and %d tests: a file is in no command's directory or is not a .txtar", len(all), len(scripts))
	}
}

// commands are what a script can call besides testscript's own. A failed one
// says what was expected and what was there.
func commands(c *client, log *capture, interrupted *atomic.Bool) map[string]func(*testscript.TestScript, bool, []string) {
	b := &builtins{client: c, log: log, interrupted: interrupted}
	return map[string]func(*testscript.TestScript, bool, []string){
		"discobox": b.discobox,
		"exits":    b.exits,
		"box":      b.box,
		"await":    b.await,
		"boot":     b.boot,
		"prints":   b.prints,
		"says":     b.says,
		"jq":       b.jq,
		"save":     b.save,
	}
}

type builtins struct {
	// client is the script's own, for what a command runs besides the script:
	// a poll through ts.Exec would fill the log and replace stdout and stderr.
	client      *client
	log         *capture
	interrupted *atomic.Bool
}

// discobox ARGS... runs the CLI, which must succeed.
func (b *builtins) discobox(ts *testscript.TestScript, neg bool, args []string) {
	if neg {
		ts.Fatalf("name the exit code instead: exits 1 discobox ...")
	}
	b.run(ts, 0, append([]string{"discobox"}, args...))
}

// exits CODE COMMAND ARGS... runs a command, which must exit with CODE.
func (b *builtins) exits(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 2 {
		ts.Fatalf("usage: exits CODE COMMAND ARGS...")
	}
	want, err := strconv.Atoi(args[0])
	ts.Check(err)
	b.run(ts, want, args[1:])
}

func (b *builtins) run(ts *testscript.TestScript, want int, args []string) {
	b.checkInterrupt(ts)
	got := 0
	if err := ts.Exec(args[0], args[1:]...); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			ts.Fatalf("%s: %v", strings.Join(args, " "), err)
		}
		got = exit.ExitCode()
	}
	const cannotPause = "cannot suspend sandbox: its pool's agent does not support it"
	if len(args) > 1 && args[1] == "pause" && os.Getenv(mustPauseEnv) == "" && strings.Contains(ts.ReadFile("stderr"), cannotPause) {
		b.log.Skip("this server's pool cannot pause a box")
	}
	if got != want {
		ts.Fatalf("%s\nwant exit code: %d\n got exit code: %d", strings.Join(args, " "), want, got)
	}
}

func (b *builtins) checkInterrupt(ts *testscript.TestScript) {
	if b.interrupted.Load() {
		ts.Fatalf("the run was interrupted")
	}
}

// box VAR [NAME] makes a box called $NAME-NAME (NAME is `box` unless given),
// waits until it can be used, and sets VAR to its ID.
func (b *builtins) box(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 1 || len(args) > 2 {
		ts.Fatalf("usage: box VAR [NAME]")
	}
	name := "box"
	if len(args) == 2 {
		name = args[1]
	}
	b.run(ts, 0, []string{"discobox", "run", "-d", "-H", "shell", "--no-source",
		"--tag", ts.Getenv("TAG"), "--name", ts.Getenv("NAME") + "-" + name, "--", "hello"})
	lines := strings.Split(ts.ReadFile("stdout"), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[1], "sbx_") {
		ts.Fatalf("discobox run -d did not print the new box")
	}
	id := strings.Fields(lines[1])[0]
	ts.Setenv(args[0], id)
	b.await(ts, false, []string{id, "ready"})
}

// await ID COLUMN VALUE waits until `discobox ls --archived` shows VALUE in
// the box's COLUMN. await ID ready waits until the box is running and its agent
// says it can be used: a box can be listed as running, and then as starting
// again, before that (#2941). Tools a box installs in the background may still
// be on their way. await ID restarted BOOT is the same, for a box whose boot
// is no longer the one `boot` saved in BOOT.
func (b *builtins) await(ts *testscript.TestScript, neg bool, args []string) {
	usage := len(args) == 3 || len(args) == 2 && args[1] == "ready"
	if neg || !usage {
		ts.Fatalf("usage: await ID COLUMN VALUE, await ID ready, or await ID restarted BOOT")
	}
	const limit = 2 * time.Minute
	id, want := args[0], strings.Join(args[1:], " ")
	look := func() (string, error) {
		value, err := b.column(ts, id, args[1])
		return args[1] + " " + value, err
	}
	if args[1] == "ready" || args[1] == "restarted" {
		want = "ready"
		look = func() (string, error) {
			state, boot, err := b.readiness(id)
			if args[1] == "restarted" && boot == args[2] {
				state = "not restarted yet"
			}
			return state, err
		}
	}
	var last string
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		b.checkInterrupt(ts)
		var err error
		if last, err = look(); err != nil {
			last = err.Error()
		}
		if last == want {
			return
		}
	}
	ts.Fatalf("waited %s for box %s\nwant: %s\n got: %s", limit, id, want, last)
}

// boot VAR ID sets VAR to what tells this boot of the box from its next one.
func (b *builtins) boot(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 2 {
		ts.Fatalf("usage: boot VAR ID")
	}
	_, boot, err := b.readiness(args[1])
	ts.Check(err)
	if boot == "" {
		ts.Fatalf("box %s does not say when it booted", args[1])
	}
	ts.Setenv(args[0], boot)
}

// column is what `discobox ls` shows for the box in the column headed name.
func (b *builtins) column(ts *testscript.TestScript, id, name string) (string, error) {
	out, err := b.client.output("ls", "--archived", "--tag", ts.Getenv("TAG"))
	if err != nil {
		return "", err
	}
	return tableCell(out, id, name)
}

// tableCell reads one cell of a table by the position of its heading, since a
// box's name can hold spaces.
func tableCell(table, id, name string) (string, error) {
	lines := strings.Split(strings.TrimRight(table, "\n"), "\n")
	header := []rune(lines[0])
	start := -1
	for i := range header {
		if (i == 0 || header[i-1] == ' ') && strings.HasPrefix(string(header[i:])+" ", name+" ") {
			start = i
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("discobox ls has no %s column: %s", name, lines[0])
	}
	end := start + len([]rune(name))
	for end < len(header) && header[end] == ' ' {
		end++
	}
	for _, line := range lines[1:] {
		if !strings.HasPrefix(line, id+" ") {
			continue
		}
		row := []rune(line)
		if end >= len(header) || end > len(row) {
			end = len(row)
		}
		return strings.TrimSpace(string(row[min(start, end):end])), nil
	}
	return "", fmt.Errorf("discobox ls does not list box %s", id)
}

// readiness is "ready", or how far the box has got, and when it started
// provisioning, which it does once each boot.
func (b *builtins) readiness(id string) (state, boot string, err error) {
	out, err := b.client.output("-o", "json", "admin", "box", "get", id)
	if err != nil {
		return "", "", err
	}
	var box struct {
		Runtime struct {
			DisplayState string
			AgentStatus  struct {
				Provision struct {
					Ready        bool
					State        string
					RunStartedAt string
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &box); err != nil {
		return "", "", err
	}
	provision := box.Runtime.AgentStatus.Provision
	state = box.Runtime.DisplayState
	if state == "running" && provision.Ready {
		return "ready", provision.RunStartedAt, nil
	}
	return fmt.Sprintf("%s, provisioning %q", state, provision.State), provision.RunStartedAt, nil
}

// prints STREAM [LINE...] checks that stdout or stderr is exactly those lines,
// or empty when none is given.
func (b *builtins) prints(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 1 {
		ts.Fatalf("usage: prints stdout|stderr [LINE...]")
	}
	want := ""
	if len(args) > 1 {
		want = strings.Join(args[1:], "\n") + "\n"
	}
	if got := ts.ReadFile(args[0]); got != want {
		ts.Fatalf("%s is not what was expected\nwant:\n%s got:\n%s", args[0], indent(want), indent(got))
	}
}

// says STREAM TEXT... checks that stdout or stderr holds each TEXT, as
// written rather than as a pattern.
func (b *builtins) says(ts *testscript.TestScript, neg bool, args []string) {
	if len(args) < 2 {
		ts.Fatalf("usage: [!] says stdout|stderr TEXT...")
	}
	got := ts.ReadFile(args[0])
	for _, text := range args[1:] {
		if strings.Contains(got, text) == neg {
			want := "want it to contain:"
			if neg {
				want = "want it not to contain:"
			}
			ts.Fatalf("%s is not what was expected\n%s\n%s got:\n%s", args[0], want, indent(text), indent(got))
		}
	}
}

// jq FILTER VALUE checks what jq makes of stdout as JSON: VALUE as compact
// JSON.
func (b *builtins) jq(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 2 {
		ts.Fatalf("usage: jq FILTER VALUE")
	}
	got, err := runJQ(ts, "-c", args[0])
	if err != nil {
		ts.Fatalf("%v", err)
	}
	if got != args[1] {
		ts.Fatalf("jq %s of stdout is not what was expected\nwant: %s\n got: %s", args[0], args[1], got)
	}
}

// save VAR [FILTER] sets VAR to stdout, or to what jq's FILTER makes of it.
func (b *builtins) save(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 1 || len(args) > 2 {
		ts.Fatalf("usage: save VAR [FILTER]")
	}
	value := strings.TrimSpace(ts.ReadFile("stdout"))
	if len(args) == 2 {
		var err error
		if value, err = runJQ(ts, "-r", args[1]); err != nil {
			ts.Fatalf("%v", err)
		}
	}
	if value == "" {
		ts.Fatalf("nothing to save in %s: stdout has no such value", args[0])
	}
	ts.Setenv(args[0], value)
}

func runJQ(ts *testscript.TestScript, format, filter string) (string, error) {
	cmd := exec.Command("jq", format, filter) //nolint:gosec,noctx // The script's own filter, over output already read.
	stdout := ts.ReadFile("stdout")
	cmd.Stdin = strings.NewReader(stdout)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("jq %s: %w: %s\nstdout was:\n%s", filter, err, out, indent(stdout))
	}
	return strings.TrimSpace(string(out)), nil
}

func indent(text string) string {
	if text == "" {
		return "    (nothing)\n"
	}
	return "    " + strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n    ") + "\n"
}

func TestTableCellReadsAColumnPastANameWithSpaces(t *testing.T) {
	const table = "ID     NAME         STATE    PROTECTED\n" +
		"sbx_1  my café box  running  yes\n" +
		"sbx_2  other        stopped  -\n"
	for _, tc := range []struct{ id, column, want string }{
		{"sbx_1", "NAME", "my café box"},
		{"sbx_1", "STATE", "running"},
		{"sbx_2", "PROTECTED", "-"},
	} {
		if got, err := tableCell(table, tc.id, tc.column); err != nil || got != tc.want {
			t.Errorf("%s of %s = %q, %v; want %q", tc.column, tc.id, got, err, tc.want)
		}
	}
	for _, tc := range [][2]string{{"sbx_3", "STATE"}, {"sbx_1", "NOPE"}} {
		if got, err := tableCell(table, tc[0], tc[1]); err == nil {
			t.Errorf("%s of %s = %q; want an error", tc[1], tc[0], got)
		}
	}
}
