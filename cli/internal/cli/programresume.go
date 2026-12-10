package cli

import (
	"errors"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/cli/internal/keys"
	"github.com/discobox-ai/discobox/pkg/execstream/client"
	"github.com/discobox-ai/discobox/pkg/programresume"
)

// A command that holds a session open — `discobox attach`, `discobox console`,
// `discobox admin terminal attach`, an admin pool console's shell — tells the
// terminal it runs in how to bring that session back over OSC 7577, the
// Program Resume Protocol (pkg/programresume). A terminal that honors it runs
// the command again when it is itself restarted, so the person comes back
// attached to the same box and terminal rather than at a shell.
//
// The command names everything by itself, since the protocol carries no
// environment, and nothing secret: see resumeArgv for how.
//
// A report is sent only to a terminal that gave this process a token, and
// only when stdout is that terminal; anywhere else nothing is written. Each
// report says the directory this process runs in, since the console takes its
// source, folder and branch from it, and a resume run elsewhere would open on
// another.
//
// It is cleared when the session is over: the person ends it (the detach
// chord, or leaving the window), or the program on the other end exits. It is
// never cleared when the command is ended by a signal or by losing its
// terminal, nor when a signal it forwarded is what ended the program: a
// terminal that is closing keeps the record to run when it comes back, which
// is what it is for. A terminal that cannot see its owner exit would otherwise
// resume a session that is gone.

// takeResumeToken is the OSC 7577 token the terminal this process runs in
// gave it, taken out of the environment so that nothing this process starts
// is handed it — the console's guard, ssh, an editor, a tool on this machine
// — as the spec asks: a process that has the token can tell the terminal
// what to run.
func takeResumeToken() string {
	token := os.Getenv(programresume.TokenEnv)
	_ = os.Unsetenv(programresume.TokenEnv)
	return token
}

// programResume reports one session's resume command to the terminal on
// stdout. A nil one is a terminal that takes no reports, and does nothing.
type programResume struct {
	out   io.Writer
	token string
	// cwd is the directory a resume runs in, empty when it is unknown.
	cwd string
	now func() time.Time
	// reported is whether a record was sent, so a session that sent none
	// clears none.
	reported atomic.Bool
}

// programResume is the reporter for out, or nil when out is not the
// terminal or the terminal gave no token.
func (a *App) programResume(out io.Writer) *programResume {
	if a.resumeToken == "" || !isTerminalStream(out) {
		return nil
	}
	cwd, _ := os.Getwd()
	return &programResume{out: out, token: a.resumeToken, cwd: cwd, now: time.Now}
}

// sequence is the report of argv, made now, or empty when there is nothing
// to send: no terminal to send it to, no command, or a report too long for
// every terminal to read. Each report is made as it is sent, because a
// terminal ignores one whose time is far from its own clock.
func (r *programResume) sequence(argv []string) string {
	if r == nil || len(argv) == 0 {
		return ""
	}
	seq, ok := programresume.Sequence(r.token, programresume.Report{PID: os.Getpid(), Time: r.now(), Argv: argv, Cwd: r.cwd})
	if !ok {
		return ""
	}
	r.reported.Store(true)
	return seq
}

// report sends argv as the session's resume command.
func (r *programResume) report(argv []string) {
	if seq := r.sequence(argv); seq != "" {
		_, _ = io.WriteString(r.out, seq)
	}
}

// clear takes back what was reported, when anything was.
func (r *programResume) clear() {
	if r == nil || !r.reported.Load() {
		return
	}
	seq, _ := programresume.Sequence(r.token, programresume.Report{PID: os.Getpid(), Time: r.now(), Clear: true})
	_, _ = io.WriteString(r.out, seq)
	r.reported.Store(false)
}

// settle clears what a terminal session reported once it has ended with err,
// when the session is over: the detach chord, or the program on the other end
// exiting (nil, or its exit status) by itself. A program that exited after
// hungUp — the session forwarded it a SIGHUP or SIGTERM and nothing was
// typed since (Session.HungUp), the terminal going away — keeps the record;
// so do a detach on a hangup (client.ErrHungUp), an interrupt and the end of
// input.
func (r *programResume) settle(err error, hungUp bool) {
	if errors.Is(err, errTerminalDetached) {
		r.clear()
		return
	}
	if hungUp || errors.Is(err, client.ErrHungUp) || errors.Is(err, client.ErrInterrupted) {
		return
	}
	var exit client.ExitError
	if err == nil || errors.As(err, &exit) {
		r.clear()
	}
}

// resumeArgv is the command line that resumes a session cmd opened on a
// discobox this App reached: this program, aimed at the primary by address
// (--server) and at the primary's project (--project), then args, which name
// the discobox by its full ID. The protocol carries no environment, so the
// resume reaches that server and project whatever its environment says: the
// project is named even when it is the default, which DISCOBOX_PROJECT would
// otherwise replace.
//
// The server is always the primary's, never a registered one's. A discobox on
// a registered server (an App made by forServer) is asked of every server by
// its full ID, as `discobox ls` lists them, with the primary's project:
// naming that server with --server would make it the resume's primary, and
// hand it whatever DISCOBOX_TOKEN the resume's environment has.
//
// It is nil — nothing is reported — when it cannot say this without a
// credential, or would hand one to the wrong server: a primary whose address
// carries one (resumableServer), or a command given its token by --token. A
// resume runs with the DISCOBOX_TOKEN of the terminal's environment, which
// was not the one this command was given for its server, and would be sent
// to it.
func (a *App) resumeArgv(cmd *cobra.Command, projectID string, args ...string) []string {
	if tokenGiven(cmd) {
		return nil
	}
	primary := a
	if a.madeFrom != nil {
		primary, projectID = a.madeFrom, a.madeFrom.projectID
	}
	if !resumableServer(primary.serverURL) {
		return nil
	}
	argv := []string{resumeProgram(), "--server", primary.serverURL}
	if projectID = strings.TrimSpace(projectID); projectID != "" {
		argv = append(argv, "--project", projectID)
	}
	return append(argv, args...)
}

// consoleResumeArgv resumes the console as cmd opened it: aimed at the
// server --server or DISCOBOX_SERVER chose, and at the project and leader the
// command line or environment chose. Left unchosen, they are the primary,
// project and leader a console started then would take. A window aimed at a
// registered server (an attach to a box there, become the console) resumes
// as the console of the primary, which lists that server too, for the reason
// resumeArgv names the primary. It is nil when resumeArgv would be.
func (a *App) consoleResumeArgv(cmd *cobra.Command, leaderFlag string) []string {
	if tokenGiven(cmd) {
		return nil
	}
	primary := a
	if a.madeFrom != nil {
		primary = a.madeFrom
	}
	argv := []string{resumeProgram()}
	if serverChosen(cmd) {
		if !resumableServer(primary.serverURL) {
			return nil
		}
		argv = append(argv, "--server", primary.serverURL)
	}
	if project := strings.TrimSpace(primary.projectID); project != "" && project != defaultProjectAlias {
		argv = append(argv, "--project", project)
	}
	argv = append(argv, "console")
	leader := leaderFlag
	if leader == "" && strings.TrimSpace(os.Getenv(keys.LeaderEnv)) != "" {
		// The environment's, as validate resolved it. Unset, the App holds
		// the default, which a console started then takes anyway.
		leader = primary.leaderKey
	}
	if leader != "" {
		argv = append(argv, "--leader", leader)
	}
	return argv
}

// tokenGiven reports whether cmd was given its API token by --token.
func tokenGiven(cmd *cobra.Command) bool {
	flag := cmd.Flags().Lookup("token")
	return flag != nil && flag.Changed
}

// resumableServer reports whether a server address can be put in a resume
// command: one that carries no credential. Only an iroh address's dial
// hints (?addr=) may ride in its query.
func resumableServer(address string) bool {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil {
		// Not a URL: a registered server's name, or a path. Neither is a
		// credential, but neither is anything this can check.
		return !strings.ContainsAny(address, "@?")
	}
	if u.User != nil {
		return false
	}
	for key := range u.Query() {
		if key != "addr" {
			return false
		}
	}
	return true
}

// resumeProgram is this program as the resume should run it: the name it
// was run by, found on PATH again, or the absolute path it was run at. A
// relative path is made absolute, since the protocol runs no relative one.
func resumeProgram() string {
	name := os.Args[0]
	if filepath.IsAbs(name) || !strings.ContainsAny(name, `/\`) {
		return name
	}
	if abs, err := filepath.Abs(name); err == nil {
		return abs
	}
	return commandName()
}

// watchTerminate reports, once asked, whether SIGTERM reached this process
// since it was called. The window turns SIGTERM into a quit that looks like
// the person's own, and a session ended by a signal keeps its record. It
// watches for the first SIGTERM only, as the window does, so a second one
// ends the process as it would have; SIGHUP is not watched at all, which
// would stop it ending the process. A nil reporter, a window that reported
// nothing, watches nothing.
func (r *programResume) watchTerminate() (terminated func() bool, stop func()) {
	if r == nil {
		return func() bool { return false }, func() {}
	}
	var got atomic.Bool
	ch := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(ch, syscall.SIGTERM)
	go func() {
		defer signal.Stop(ch)
		select {
		case <-ch:
			got.Store(true)
		case <-done:
		}
	}()
	var once sync.Once
	return func() bool { return got.Load() || len(ch) > 0 }, func() { once.Do(func() { close(done) }) }
}
