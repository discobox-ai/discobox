package cli

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/cli/internal/keys"
	"github.com/discobox-ai/discobox/pkg/execstream/client"
	"github.com/discobox-ai/discobox/pkg/programresume"
)

const testResumeToken = "0123456789abcdef0123456789abcdef" //nolint:gosec // a test's OSC 7577 token.

// resumeReport is one OSC 7577 report as a terminal would read it: its mac
// checked against the token, its argv decoded.
type resumeReport struct {
	argv  []string
	cwd   string
	clear bool
}

var resumeSequence = regexp.MustCompile("\x1b\\]7577;([^\x1b]*)\x1b\\\\")

// resumeReports reads every report in out, failing on one that a terminal
// holding token would not take.
func resumeReports(t *testing.T, out []byte, token string) []resumeReport {
	t.Helper()
	var reports []resumeReport
	for _, match := range resumeSequence.FindAllSubmatch(out, -1) {
		body, mac, ok := strings.Cut(string(match[1]), ":mac=")
		if !ok || mac != programresume.MAC(body, token) {
			t.Fatalf("report %q is not signed with the terminal's token", match[1])
		}
		var report resumeReport
		for _, pair := range strings.Split(body, ":") {
			key, value, _ := strings.Cut(pair, "=")
			switch key {
			case "pid":
				if value != strconv.Itoa(os.Getpid()) {
					t.Fatalf("report %q is owned by pid %s, not this process", body, value)
				}
			case "time":
				at, err := strconv.ParseInt(value, 10, 64)
				if err != nil || time.Since(time.Unix(at, 0)).Abs() > time.Minute {
					t.Fatalf("report %q is not made now", body)
				}
			case "clear":
				report.clear = value == "1"
			case "argv":
				for _, element := range strings.Split(value, ",") {
					arg, err := base64.StdEncoding.DecodeString(element)
					if err != nil {
						t.Fatalf("argv element %q: %v", element, err)
					}
					report.argv = append(report.argv, string(arg))
				}
			case "cwd":
				cwd, err := base64.StdEncoding.DecodeString(value)
				if err != nil {
					t.Fatalf("cwd %q: %v", value, err)
				}
				report.cwd = string(cwd)
			}
		}
		reports = append(reports, report)
	}
	return reports
}

// The token is the terminal's secret: the process keeps it to itself, and
// nothing it starts inherits it.
func TestTakeResumeTokenRemovesItFromTheEnvironment(t *testing.T) {
	t.Setenv(programresume.TokenEnv, testResumeToken)
	if got := takeResumeToken(); got != testResumeToken {
		t.Fatalf("takeResumeToken = %q, want the terminal's", got)
	}
	if _, set := os.LookupEnv(programresume.TokenEnv); set {
		t.Fatalf("%s is still in the environment", programresume.TokenEnv)
	}
}

// resumeCommand is a command with the root's --server and --token flags,
// as a resume reads them.
func resumeCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "attach"}
	cmd.Flags().String("server", "", "")
	cmd.Flags().String("token", "", "")
	return cmd
}

// A resume names the box by its full ID on the primary by its address, so it
// needs nothing from the environment, and carries no credential: not the
// token the command was given, not one in the server's address.
func TestResumeArgvNamesEverythingAndNoCredential(t *testing.T) {
	const secret = "sekret-api-token" //nolint:gosec // a test credential.
	t.Setenv("DISCOBOX_TOKEN", secret)
	cmd := resumeCommand()
	for _, server := range []string{
		"https://discobox.example.com",
		"unix:///home/me/.local/share/discobox/discobox.sock",
		"discobox://k51qzi5uqu5dgutdk6i1ynyzgkqngpha5xpgia3a5qqp4jsh0u4csozksxel3r?addr=192.0.2.1:4433",
	} {
		a := &App{serverURL: server, token: secret}
		argv := a.resumeArgv(cmd, "prj_1", "attach", "sbx_9qk5n25t2hh2rv00")
		want := []string{resumeProgram(), "--server", server, "--project", "prj_1", "attach", "sbx_9qk5n25t2hh2rv00"}
		if !slices.Equal(argv, want) {
			t.Fatalf("server %s: resumeArgv = %q, want %q", server, argv, want)
		}
		if strings.Contains(strings.Join(argv, " "), secret) {
			t.Fatalf("server %s: resume %q carries the API token", server, argv)
		}
	}
	// The default project is named too: the resume's environment may name
	// another in DISCOBOX_PROJECT.
	a := &App{serverURL: "https://discobox.example.com"}
	want := []string{resumeProgram(), "--server", "https://discobox.example.com", "--project", defaultProjectAlias, "attach", "sbx_9qk5n25t2hh2rv00"}
	if argv := a.resumeArgv(cmd, defaultProjectAlias, "attach", "sbx_9qk5n25t2hh2rv00"); !slices.Equal(argv, want) {
		t.Fatalf("the default project: resumeArgv = %q, want %q", argv, want)
	}
	// A box on a registered server is asked of every server by its full ID,
	// from the primary with the primary's project: --server <registered>
	// would make that server the resume's primary, and send it the
	// environment's DISCOBOX_TOKEN.
	for _, project := range []string{"prj_home", defaultProjectAlias} {
		primary := &App{serverURL: "https://primary.example.com", projectID: project, token: secret}
		registered := primary.forServer("https://other.example.com")
		want := []string{resumeProgram(), "--server", "https://primary.example.com", "--project", project, "attach", "sbx_9qk5n25t2hh2rv00"}
		if argv := registered.resumeArgv(cmd, "prj_9", "attach", "sbx_9qk5n25t2hh2rv00"); !slices.Equal(argv, want) {
			t.Fatalf("a box on a registered server: resumeArgv = %q, want %q", argv, want)
		}
	}
	for _, server := range []string{
		"https://me:" + secret + "@discobox.example.com",
		"https://" + secret + "@discobox.example.com",
		"https://discobox.example.com/?token=" + secret,
	} {
		a := &App{serverURL: server}
		if argv := a.resumeArgv(cmd, "prj_1", "attach", "sbx_9qk5n25t2hh2rv00"); argv != nil {
			t.Fatalf("server %s: resumeArgv = %q, want no resume for an address with a credential", server, argv)
		}
	}
}

// A command given its token by --token reports nothing: the resume would
// run with the terminal environment's DISCOBOX_TOKEN, which was given for
// another server, and send it to this one.
func TestNoResumeForATokenGivenByFlag(t *testing.T) {
	cmd := resumeCommand()
	_ = cmd.Flags().Set("token", "sekret-api-token")
	a := &App{serverURL: "https://discobox.example.com", token: "sekret-api-token"} //nolint:gosec // a test credential.
	if argv := a.resumeArgv(cmd, "prj_1", "attach", "sbx_9qk5n25t2hh2rv00"); argv != nil {
		t.Fatalf("resumeArgv = %q, want none", argv)
	}
	if argv := a.consoleResumeArgv(cmd, ""); argv != nil {
		t.Fatalf("consoleResumeArgv = %q, want none", argv)
	}
}

// The console resumes as it was opened: the server only when one was chosen,
// and the project and leader chosen.
func TestConsoleResumeArgv(t *testing.T) {
	t.Setenv(serverEnv, "")
	t.Setenv(keys.LeaderEnv, "")
	cmd := resumeCommand()
	// validate resolves the default leader onto every App: unchosen, it is
	// not the resume's to pin.
	a := &App{serverURL: "unix:///run/discobox.sock", projectID: defaultProjectAlias, leaderKey: keys.DefaultLeader}
	if got, want := a.consoleResumeArgv(cmd, ""), []string{resumeProgram(), "console"}; !slices.Equal(got, want) {
		t.Fatalf("unchosen: %q, want %q", got, want)
	}
	// A window aimed at a registered server resumes as the primary's
	// console, which lists that server too.
	if got, want := a.forServer("https://other.example.com").consoleResumeArgv(cmd, ""), []string{resumeProgram(), "console"}; !slices.Equal(got, want) {
		t.Fatalf("registered, unchosen: %q, want %q", got, want)
	}
	_ = cmd.Flags().Set("server", "https://discobox.example.com")
	a = &App{serverURL: "https://discobox.example.com", projectID: "prj_2"}
	want := []string{resumeProgram(), "--server", "https://discobox.example.com", "--project", "prj_2", "console", "--leader", "b"}
	if got := a.consoleResumeArgv(cmd, "b"); !slices.Equal(got, want) {
		t.Fatalf("chosen: %q, want %q", got, want)
	}
	// A leader the environment chose (as validate resolves it) is the
	// resume's too, since the resume's environment need not say it.
	t.Setenv(keys.LeaderEnv, "alt+g")
	a.leaderKey = "alt+g"
	want = []string{resumeProgram(), "--server", "https://discobox.example.com", "--project", "prj_2", "console", "--leader", "alt+g"}
	if got := a.consoleResumeArgv(cmd, ""); !slices.Equal(got, want) {
		t.Fatalf("leader from the environment: %q, want %q", got, want)
	}
	// A chosen primary stays the console's when the window was aimed at a
	// registered server.
	if got := a.forServer("https://other.example.com").consoleResumeArgv(cmd, ""); !slices.Equal(got, want) {
		t.Fatalf("registered, chosen: %q, want %q", got, want)
	}
	a = &App{serverURL: "https://me:pw@discobox.example.com"} //nolint:gosec // a credential the resume must leave out.
	if got := a.consoleResumeArgv(cmd, ""); got != nil {
		t.Fatalf("a server with a credential: %q, want no resume", got)
	}
}

// A report is signed with the token, never carries it, says the directory to
// resume in, and a clear follows only a report.
func TestProgramResumeReportsAndClears(t *testing.T) {
	var out bytes.Buffer
	r := &programResume{out: &out, token: testResumeToken, cwd: "/home/me/src/app", now: time.Now}
	r.clear()
	if out.Len() != 0 {
		t.Fatalf("a clear with nothing reported wrote %q", out.String())
	}
	argv := []string{"discobox", "--server", "https://discobox.example.com", "attach", "sbx_9qk5n25t2hh2rv00"}
	r.report(argv)
	r.clear()
	if strings.Contains(out.String(), testResumeToken) {
		t.Fatal("a report carries the token")
	}
	reports := resumeReports(t, out.Bytes(), testResumeToken)
	if len(reports) != 2 || !slices.Equal(reports[0].argv, argv) || reports[0].cwd != "/home/me/src/app" || !reports[1].clear {
		t.Fatalf("reports %+v, want the command in its directory, then a clear", reports)
	}
}

// settled reports whether settle, or settleWindow, cleared a session's
// record.
func settled(t *testing.T, settle func(*programResume)) bool {
	t.Helper()
	var out bytes.Buffer
	r := &programResume{out: &out, token: testResumeToken, now: time.Now}
	r.report([]string{"discobox", "attach", "sbx_9qk5n25t2hh2rv00"})
	settle(r)
	reports := resumeReports(t, out.Bytes(), testResumeToken)
	return len(reports) == 2 && reports[1].clear
}

// A terminal session's record is cleared once the session is over: the
// person detached, or its program exited by itself. A program a forwarded
// SIGHUP or SIGTERM ended, an interrupt, the end of input and a broken stream
// leave it for the terminal to resume.
func TestProgramResumeSettle(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		hungUp bool
		clears bool
	}{
		{name: "the detach chord", err: errTerminalDetached, clears: true},
		{name: "the detach chord after a signal", err: errTerminalDetached, hungUp: true, clears: true},
		{name: "the program exited", err: nil, clears: true},
		{name: "the program exited with a status", err: client.ExitError{Code: 3}, clears: true},
		{name: "a forwarded signal ended the program", err: client.ExitError{Code: 129}, hungUp: true},
		{name: "a forwarded signal, then the stream ended", err: nil, hungUp: true},
		{name: "interrupted", err: fmt.Errorf("%w: %w", client.ErrInterrupted, client.ExitError{Code: 130})},
		{name: "input ended", err: errInputEnded},
		{name: "the stream broke", err: errors.New("websocket: closed")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := settled(t, func(r *programResume) { r.settle(tt.err, tt.hungUp) }); got != tt.clears {
				t.Fatalf("cleared = %v, want %v", got, tt.clears)
			}
		})
	}
}

// The window's record is cleared when the person closes it, and kept when a
// SIGTERM (which the window turns into a quit), a kill or an interrupt ends it.
func TestProgramResumeSettleWindow(t *testing.T) {
	for _, tt := range []struct {
		name       string
		err        error
		terminated bool
		clears     bool
	}{
		{name: "the person quit", err: nil, clears: true},
		{name: "SIGTERM", err: nil, terminated: true},
		{name: "killed", err: tea.ErrProgramKilled},
		{name: "interrupted", err: tea.ErrInterrupted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := settled(t, func(r *programResume) { r.settleWindow(tt.err, tt.terminated) }); got != tt.clears {
				t.Fatalf("cleared = %v, want %v", got, tt.clears)
			}
		})
	}
}

// A terminal that gave no token, or output that is no terminal, is told
// nothing.
func TestNoProgramResumeWithoutTokenOrTerminal(t *testing.T) {
	if r := (&App{}).programResume(os.Stdout); r != nil {
		t.Fatal("a reporter without a token")
	}
	if r := (&App{resumeToken: testResumeToken}).programResume(&bytes.Buffer{}); r != nil {
		t.Fatal("a reporter for output that is no terminal")
	}
	var r *programResume
	r.report([]string{"discobox"})
	r.clear()
}
