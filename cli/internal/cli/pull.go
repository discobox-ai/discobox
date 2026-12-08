package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	execclient "github.com/discobox-ai/discobox/pkg/execstream/client"
	"github.com/discobox-ai/discobox/pkg/tools"
)

// newPullCommand implements `discobox pull` (ADR 26-12-02-789): git pull with
// a discobox where git takes the repository. The box's branches are fetched
// over the `tools ssh` session into refs/remotes/discobox-<ID>/, and git pull
// merges them here, from this repository, in the user's own environment.
func (a *App) newPullCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pull [GIT_PULL_OPTION...] [DISCOBOX [BRANCH...]]",
		Short: "Pull a discobox's commits into this checkout",
		Long: `Bring a discobox's commits into this machine's checkout with git pull.

This is git pull with DISCOBOX where git takes the repository. Each BRANCH is
a branch in the discobox's working tree; without one, the branch it has
checked out. The branches are fetched into refs/remotes/discobox-<ID>/, then
"git pull" merges them into the branch checked out here, or rebases onto them
with --rebase, as your git configuration says. git pull's options are passed to
it as they are.

The fetch reaches the discobox over this CLI's own connection, the way
"discobox tools ssh" does: nothing is written to your ssh_config, no remote
is added, and the discobox needs no credentials of its own. The first pull
enrolls an ssh key in the project, as "tools ssh" does.

DISCOBOX is the NAME "discobox ls" prints, an ID, or a short prefix of one;
without it the only discobox there is, or a pick. It is the first argument
that is not an option, or the one after --. A long option of git pull's that
takes its value as the next word (--depth 3) is recognized only spelled in
full; --depth=3 always works. discobox's own flags go before "pull".

--source SLUG pulls from the working tree of that source of the discobox
rather than its primary one.`,
		Example: `  discobox pull mybox
  discobox pull --rebase mybox
  discobox pull mybox main
  discobox pull --source docs mybox`,
		// git pull's options are git's: cobra would refuse every one of them
		// as unknown before reaching here.
		DisableFlagParsing: true,
		ValidArgsFunction:  a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
				return cmd.Help()
			}
			line, err := parsePullArgs(args, func(name string) bool {
				return cmd.Root().PersistentFlags().Lookup(name) != nil
			})
			if err != nil {
				return err
			}
			return a.runPull(cmd, line)
		},
	}
	return cmd
}

// pullLine is a `discobox pull` command line taken apart: git pull's own
// options, the discobox, the branches in it, and the source slug this command
// takes for itself.
type pullLine struct {
	options []string
	target  string
	// targeted is whether the line named a discobox at all: one named
	// blank is still named, and names nothing.
	targeted bool
	branches []string
	source   string
}

// gitPullOptionsWithValue are git pull's options that take a value as the
// next word, by the spelling `git pull -h` gives. The table exists for the
// reason ssh's does (splitSSHArgs): DISCOBOX is the first word that is not an
// option, and the value of `-s ours` is not one.
var (
	gitPullShortWithValue = map[rune]bool{'s': true, 'X': true, 'o': true}
	// An optional value is only ever attached (-rmerges), so the rest of the
	// bundle is it.
	gitPullShortOptionalValue = map[rune]bool{'r': true, 'S': true, 'j': true}
	gitPullLongWithValue      = map[string]bool{
		"cleanup": true, "strategy": true, "strategy-option": true,
		"upload-pack": true, "depth": true, "shallow-since": true,
		"shallow-exclude": true, "deepen": true, "refmap": true,
		"server-option": true, "negotiation-tip": true,
	}
)

// parsePullArgs reads `[GIT_PULL_OPTION...] [DISCOBOX [BRANCH...]]`. git pull
// reads options among its arguments too, so an option anywhere is git's and
// keeps its order among the others; the words that are not options are
// DISCOBOX and then its branches, and every word after -- is one of those.
// --source is this command's own. A long flag the root takes (rootFlag) is
// refused rather than handed to git: the root reads its flags only before
// the command.
func parsePullArgs(args []string, rootFlag func(name string) bool) (pullLine, error) {
	var line pullLine
	positional := func(word string) error {
		if !line.targeted {
			line.target, line.targeted = word, true
			return nil
		}
		if strings.Contains(word, ":") || strings.HasPrefix(word, "+") || word == "" {
			return fmt.Errorf("%q: name a branch in the discobox, not a refspec; it is fetched into refs/remotes/discobox-<ID>/", word)
		}
		line.branches = append(line.branches, word)
		return nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			for _, word := range args[i+1:] {
				if err := positional(word); err != nil {
					return pullLine{}, err
				}
			}
			return line, nil
		}
		if arg == "--source" || strings.HasPrefix(arg, "--source=") {
			value, ok := strings.CutPrefix(arg, "--source=")
			if !ok {
				value = ""
				if i+1 < len(args) {
					i++
					value = args[i]
				}
			}
			if value == "" {
				return pullLine{}, errors.New("--source needs a source's slug")
			}
			line.source = value
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if err := positional(arg); err != nil {
				return pullLine{}, err
			}
			continue
		}
		if name, ok := strings.CutPrefix(arg, "--"); ok {
			name, _, _ = strings.Cut(name, "=")
			if rootFlag != nil && rootFlag(name) {
				return pullLine{}, fmt.Errorf("--%s is discobox's own flag and goes before pull: %s --%s VALUE pull DISCOBOX", name, commandName(), name)
			}
		}
		line.options = append(line.options, arg)
		if name, ok := strings.CutPrefix(arg, "--"); ok {
			if gitPullLongWithValue[name] && i+1 < len(args) {
				i++
				line.options = append(line.options, args[i])
			}
			continue
		}
		runes := []rune(arg[1:])
		for index, letter := range runes {
			if gitPullShortOptionalValue[letter] {
				break
			}
			if gitPullShortWithValue[letter] {
				if index == len(runes)-1 && i+1 < len(args) {
					i++
					line.options = append(line.options, args[i])
				}
				break
			}
		}
	}
	return line, nil
}

// runPull resolves the discobox and its working tree, fetches its branches
// over the box's ssh session, and has git pull merge them here.
func (a *App) runPull(cmd *cobra.Command, line pullLine) error {
	ctx := cmd.Context()
	var app *App
	var projectID, sandboxID string
	var client *apiclientgen.Client
	var err error
	if line.targeted {
		app, projectID, sandboxID, client, err = a.selectSandbox(cmd, line.target)
	} else {
		app, projectID, sandboxID, client, err = a.pickSandbox(cmd)
	}
	if err != nil {
		return err
	}
	folder, err := app.pullFolder(ctx, client, projectID, sandboxID, line.source)
	if err != nil {
		return err
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return fmt.Errorf("ssh is not installed: %w", err)
	}
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("git is not installed: %w", err)
	}
	session, err := app.startSSHClientSession(cmd, client, projectID)
	if err != nil {
		return err
	}
	defer session.close()
	// The fetch runs no hooks: it carries the token the ProxyCommand needs,
	// and nothing of the user's has any business with it.
	noHooks, err := os.MkdirTemp("", "discobox-pull-hooks-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(noHooks) }()

	sshCommand := gitSSHCommand(sshPath, append([]string{"-l", sandboxID}, session.options...))
	box := pullFromBox{
		url:        tools.Remote{Host: sshClientHost(sandboxID), Workdir: folder}.GitURL(),
		sshCommand: sshCommand,
		env: append(session.env,
			"GIT_SSH_COMMAND="+sshCommand,
			"GIT_SSH_VARIANT=ssh",
			"GIT_TERMINAL_PROMPT=0",
		),
		noHooks: noHooks,
		stdout:  cmd.OutOrStdout(),
		stderr:  cmd.ErrOrStderr(),
	}
	if a.debug {
		box.trace = cmd.ErrOrStderr()
	}

	branches := line.branches
	if len(branches) == 0 {
		branch, err := box.checkedOutBranch(ctx)
		if err != nil {
			return err
		}
		branches = []string{branch}
	}
	refs := make([]string, len(branches))
	refspecs := make([]string, len(branches))
	for i, branch := range branches {
		// The box names its own branch, and a name the user typed goes
		// into the same refspec, so both are held to git's rule for a
		// branch and to the terminal's.
		if err := checkPullBranch(ctx, branch); err != nil {
			return err
		}
		refs[i] = pullTrackingRef(sandboxID, branch)
		refspecs[i] = "+refs/heads/" + branch + ":" + refs[i]
	}
	// Git shows a fetch's progress only on a terminal, and its stderr here
	// is a pipe through the escaping writer.
	box.progress = isTerminalStream(cmd.ErrOrStderr()) && !pullQuiet(line.options)
	if err := box.fetch(ctx, refspecs); err != nil {
		return err
	}
	// git pull prints what it merges as it is, and what it merges came from
	// the box, so a pull that would print something a terminal acts on is
	// refused before it starts.
	if err := checkPulledText(ctx, refs); err != nil {
		return err
	}

	// The merge is git pull's, from this repository, in the user's own
	// environment: no ssh of the box's, no token, every other remote reached
	// the way it always is.
	args := append([]string{"pull"}, line.options...)
	args = append(args, ".")
	args = append(args, refs...)
	box.traceGit(args)
	merge := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: git, with the user's own git pull options.
	merge.Stdin, merge.Stdout, merge.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	return gitExitStatus(merge.Run())
}

// gitExitStatus reports git's exit status as this command's own, the way an
// attached process's is: a silent exit with that code rather than a wrapper's
// message over git's.
func gitExitStatus(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return execclient.ExitError{Code: exitErr.ExitCode()}
	}
	return err
}

// pullQuiet reports whether git pull's options ask for no progress.
func pullQuiet(options []string) bool {
	for _, option := range options {
		if option == "--quiet" || option == "--no-progress" {
			return true
		}
		if strings.HasPrefix(option, "--") || !strings.HasPrefix(option, "-") {
			continue
		}
		// A bundle (-qv) is quiet if q comes before any letter whose value
		// takes the rest of it.
		for _, letter := range option[1:] {
			if letter == 'q' {
				return true
			}
			if gitPullShortWithValue[letter] || gitPullShortOptionalValue[letter] {
				break
			}
		}
	}
	return false
}

// checkPullBranch refuses a branch name git would not take as one, or that
// holds a character a terminal acts on: it reaches the refspec, the ref
// written here, and git's messages.
func checkPullBranch(ctx context.Context, branch string) error {
	if terminalControl(branch, nil) {
		return fmt.Errorf("\"%s\" is not a branch name this pulls", terminalSafe(branch))
	}
	check := exec.CommandContext(ctx, "git", "check-ref-format", "--branch", branch) //nolint:gosec // G204: a fixed git command; the name is one argument.
	if err := check.Run(); err != nil {
		return fmt.Errorf("\"%s\" is not a branch name git takes", terminalSafe(branch))
	}
	return nil
}

// checkPulledText refuses refs that would have the merge print text a
// terminal acts on. git pull prints the paths it merges as they are
// (Auto-merging, CONFLICT), quotes a value from a .gitattributes or
// .gitmodules it checks out in its own errors, and can quote the subjects of
// the commits it brings (merge.log). Only what the box brings is read: the
// paths changed since the merge base (every path with no HEAD or no history
// in common), the attribute and submodule files among them, and the messages
// of commits HEAD lacks.
func checkPulledText(ctx context.Context, refs []string) error {
	// Every listing runs at the top of the work tree with plumbing, which no
	// directory the user stands in and no diff.relative narrows.
	top, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return fmt.Errorf("find this repository's top: %w", err)
	}
	local := func(args ...string) (string, error) {
		run := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: fixed git commands over refs this command wrote.
		run.Dir = strings.TrimRight(string(top), "\r\n")
		out, err := run.Output()
		return string(out), err
	}
	_, headErr := local("rev-parse", "--verify", "--quiet", "HEAD")
	for _, ref := range refs {
		// What the box brought is what changed since the merge base; with
		// no HEAD or no history in common, all of it.
		var paths string
		base, baseErr := "", headErr
		if headErr == nil {
			base, baseErr = local("merge-base", "HEAD", ref)
		}
		if baseErr == nil {
			paths, err = local("diff-tree", "-r", "-z", "--name-only", "--no-renames", "--diff-filter=d", strings.TrimSpace(base), ref)
		} else {
			paths, err = local("ls-tree", "-r", "-z", "--full-tree", "--name-only", ref)
		}
		if err != nil {
			return fmt.Errorf("list what %s brings: %w", ref, err)
		}
		for _, path := range strings.Split(paths, "\x00") {
			if path == "" {
				continue
			}
			if terminalControl(path, nil) {
				return fmt.Errorf("not pulling: %s holds a path a terminal would act on, \"%s\"", ref, terminalSafe(path))
			}
			if !gitReadsAsConfig(path[strings.LastIndex(path, "/")+1:]) {
				continue
			}
			content, err := local("cat-file", "blob", ref+":"+path)
			if err != nil {
				return fmt.Errorf("read %s on %s: %w", terminalSafe(path), ref, err)
			}
			if terminalControl(content, func(r rune) bool { return isLayoutRune(r) || r == '\r' }) {
				return fmt.Errorf("not pulling: %s on %s holds a character a terminal would act on", terminalSafe(path), ref)
			}
		}
		span := ref
		if headErr == nil {
			span = "HEAD.." + ref
		}
		messages, err := local("log", "--no-show-signature", "-z", "--format=%B", span)
		if err != nil {
			return fmt.Errorf("read what %s brings: %w", ref, err)
		}
		for _, message := range strings.Split(messages, "\x00") {
			// A message written on Windows ends its lines with \r\n, which
			// moves nothing a reader sees.
			if terminalControl(strings.ReplaceAll(message, "\r\n", "\n"), isLayoutRune) {
				return fmt.Errorf("not pulling: a commit on %s has a message a terminal would act on: \"%s\"", ref, terminalSafe(message))
			}
		}
	}
	return nil
}

// gitReadsAsConfig reports whether a file named base is one git may read, on
// some file system, as .gitattributes or .gitmodules, whose values git quotes
// in its errors. A case-insensitive disk reads .GITATTRIBUTES as one; HFS+
// ignores some invisible characters in a name; NTFS ignores trailing dots
// and spaces and answers to a short name (git's own is_ntfs_dotgit checks
// the same forms).
func gitReadsAsConfig(base string) bool {
	name := strings.Map(func(r rune) rune {
		if r == 0xfeff || (r >= 0x200c && r <= 0x200f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x206a && r <= 0x206f) {
			return -1
		}
		return r
	}, base)
	name = strings.ToLower(strings.TrimRight(name, ". "))
	switch name {
	case ".gitattributes", ".gitmodules":
		return true
	}
	for _, short := range []string{"gitatt~", "gi7d29~", "gitmod~", "gi7eba~"} {
		if strings.HasPrefix(name, short) {
			return true
		}
	}
	return false
}

// terminalControl reports whether s holds something a terminal acts on rather
// than shows, other than what keep allows: a C0 control, DEL, a C1 control
// (as a rune, or as the raw byte a terminal in 8-bit mode reads), or a
// bidirectional override. Narrower than terminalSafe, which escapes for
// display everything unicode.IsPrint does not take, a no-break space and an
// emoji's joiner included: this decides whether to refuse a repository's
// file names, which may hold those.
func terminalControl(s string, keep func(rune) bool) bool {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		switch {
		case r == utf8.RuneError && size == 1:
			if b := s[i-1]; b >= 0x80 && b <= 0x9f {
				return true
			}
		case keep != nil && keep(r):
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f,
			r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return true
		}
	}
	return false
}

// pullTrackingRef is the ref a branch of the box is fetched into.
func pullTrackingRef(sandboxID, branch string) string {
	return "refs/remotes/discobox-" + sandboxID + "/" + branch
}

// pullFromBox runs the git commands that reach the box: with the box's ssh,
// no hooks, and what they print escaped, since the box writes it.
type pullFromBox struct {
	url string
	// sshCommand is GIT_SSH_COMMAND, also in env, kept for --debug.
	sshCommand     string
	env            []string
	noHooks        string
	stdout, stderr io.Writer
	trace          io.Writer
	// progress asks the fetch for progress, which git otherwise shows only
	// on a terminal.
	progress bool
}

func (b pullFromBox) traceGit(args []string) {
	if b.trace != nil {
		fmt.Fprintf(b.trace, "+ git %s\n", terminalSafe(strings.Join(args, " ")))
	}
}

func (b pullFromBox) git(ctx context.Context, stdout io.Writer, args ...string) error {
	args = append([]string{"-c", "core.hooksPath=" + b.noHooks}, args...)
	if b.trace != nil {
		// The ssh command names the key, the pinned host key and the
		// ProxyCommand, never the token, which travels in the environment.
		fmt.Fprintf(b.trace, "+ GIT_SSH_COMMAND=%s git %s\n", terminalSafe(shellQuote(b.sshCommand, false)), terminalSafe(strings.Join(args, " ")))
	}
	// Progress redraws its line with \r, which stays; everything else a
	// terminal would act on is the box's to have escaped.
	keep := func(r rune) bool { return isLayoutRune(r) || r == '\r' }
	errOut := &terminalSafeWriter{dst: b.stderr, keep: keep}
	run := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: git, with this command's own arguments.
	run.Env = b.env
	run.Stdout = stdout
	run.Stderr = errOut
	err := run.Run()
	_ = errOut.Flush()
	return gitExitStatus(err)
}

// checkedOutBranch is the branch the box's working tree has checked out.
func (b pullFromBox) checkedOutBranch(ctx context.Context) (string, error) {
	var out strings.Builder
	if err := b.git(ctx, &out, "ls-remote", "--symref", b.url, "HEAD"); err != nil {
		return "", err
	}
	for _, row := range strings.Split(out.String(), "\n") {
		if target, ok := strings.CutPrefix(row, "ref: refs/heads/"); ok {
			branch, _, _ := strings.Cut(target, "\t")
			return branch, nil
		}
	}
	return "", errors.New("the discobox has no branch checked out; name the branch to pull")
}

// fetch fetches refspecs from the box, with no tags and no submodules: a
// submodule's remote is not the box's, and only the merge after this may
// reach it.
func (b pullFromBox) fetch(ctx context.Context, refspecs []string) error {
	out := &terminalSafeWriter{dst: b.stdout, keep: func(r rune) bool { return isLayoutRune(r) || r == '\r' }}
	defer func() { _ = out.Flush() }()
	args := []string{"fetch", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head"}
	if b.progress {
		args = append(args, "--progress")
	}
	args = append(append(args, b.url), refspecs...)
	return b.git(ctx, out, args...)
}

// pullFolder is the working tree in the discobox the branches are fetched
// from: the primary source's, or the one slug names.
func (a *App) pullFolder(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID, slug string) (string, error) {
	res, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return "", err
	}
	sandbox, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return "", err
	}
	folder, err := sandboxSSHFolder(sandbox, slug)
	if err != nil {
		return "", err
	}
	if folder == "" {
		return "", fmt.Errorf("discobox %s has no source to pull from", sandboxID)
	}
	return folder, nil
}

// gitSSHCommand is GIT_SSH_COMMAND for the box's ssh session: the ssh `tools
// ssh` runs, with the session's options. Git hands the value to a POSIX shell
// on every platform — Git for Windows runs its own sh — so every word is
// quoted for one; the ProxyCommand inside is already spelled for the ssh that
// reads it.
func gitSSHCommand(sshPath string, options []string) string {
	words := make([]string, 0, len(options)+1)
	words = append(words, shellQuote(sshPath, false))
	for _, option := range options {
		words = append(words, shellQuote(option, false))
	}
	return strings.Join(words, " ")
}
