package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/tools"
)

// TestParsePullArgsFindsTheDiscoboxAmongGitPullsOptions: DISCOBOX sits where
// git pull takes its repository, so it is the first word that is not an
// option — and not the value an option such as -s takes as the next word.
func TestParsePullArgsFindsTheDiscoboxAmongGitPullsOptions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want pullLine
	}{
		{nil, pullLine{}},
		{[]string{"mybox"}, pullLine{target: "mybox", targeted: true}},
		{[]string{"--rebase", "mybox", "main"}, pullLine{options: []string{"--rebase"}, target: "mybox", targeted: true, branches: []string{"main"}}},
		{[]string{"--ff-only"}, pullLine{options: []string{"--ff-only"}}},
		{[]string{"-s", "ours", "mybox"}, pullLine{options: []string{"-s", "ours"}, target: "mybox", targeted: true}},
		{[]string{"-vs", "ours", "mybox"}, pullLine{options: []string{"-vs", "ours"}, target: "mybox", targeted: true}},
		{[]string{"-Xtheirs", "mybox"}, pullLine{options: []string{"-Xtheirs"}, target: "mybox", targeted: true}},
		{[]string{"-rmerges", "mybox"}, pullLine{options: []string{"-rmerges"}, target: "mybox", targeted: true}},
		{[]string{"-r", "mybox"}, pullLine{options: []string{"-r"}, target: "mybox", targeted: true}},
		{[]string{"--depth", "3", "mybox"}, pullLine{options: []string{"--depth", "3"}, target: "mybox", targeted: true}},
		{[]string{"--depth=3", "mybox"}, pullLine{options: []string{"--depth=3"}, target: "mybox", targeted: true}},
		{[]string{"--no-ff", "--", "-odd-name", "main"}, pullLine{options: []string{"--no-ff"}, target: "-odd-name", targeted: true, branches: []string{"main"}}},
		// git pull reads options among its arguments, and so does this.
		{[]string{"mybox", "--rebase", "main", "dev"}, pullLine{options: []string{"--rebase"}, target: "mybox", targeted: true, branches: []string{"main", "dev"}}},
		{[]string{"--source", "docs", "mybox"}, pullLine{source: "docs", target: "mybox", targeted: true}},
		{[]string{"--source=docs", "--rebase"}, pullLine{source: "docs", options: []string{"--rebase"}}},
	} {
		got, err := parsePullArgs(tc.args, nil)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%v: got %+v, want %+v", tc.args, got, tc.want)
		}
	}
}

// TestParsePullArgsRefusesWhatGitWouldMisread: a missing slug, a refspec
// where a branch goes (the destination is this command's), and discobox's own
// flag after `pull`, which the root never reads there and git would refuse
// after the box was already resolved by its value.
func TestParsePullArgsRefusesWhatGitWouldMisread(t *testing.T) {
	rootFlag := func(name string) bool { return name == "project" || name == "server" }
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--source"}, "--source needs"},
		{[]string{"--source="}, "--source needs"},
		{[]string{"mybox", "main:theirs"}, "not a refspec"},
		{[]string{"mybox", "+main"}, "not a refspec"},
		{[]string{"--project", "work", "mybox"}, "goes before pull"},
		{[]string{"mybox", "--server=x"}, "goes before pull"},
	} {
		if _, err := parsePullArgs(tc.args, rootFlag); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: error = %v, want %q", tc.args, err, tc.want)
		}
	}
}

// TestPullDoesNotParseGitFlags: cobra must leave git pull's options alone.
// The dead server fails the command after argument parsing, which is the
// point: it got that far.
func TestPullDoesNotParseGitFlags(t *testing.T) {
	cmd := NewRootCommand()
	cmd.SetOut(new(strings.Builder))
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{
		"--server", "unix:///nonexistent/discobox-test.sock", "--auto-start-server=false",
		"--project", "project-1", "pull", "--rebase", "-X", "theirs", "mybox", "main",
	})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected the dead server to fail the command")
	}
	for _, rejected := range []string{"unknown shorthand flag", "unknown flag", "flag needs an argument"} {
		if strings.Contains(err.Error(), rejected) {
			t.Fatalf("git's options were parsed as discobox's: %v", err)
		}
	}
}

// TestPullFetchesThroughTheBoxsSSHAndMergesWithout drives real git the way
// runPull does: the box's branch found and fetched through a stand-in ssh that
// records what it was given and runs the remote command here, against a
// directory standing in for the box's working tree, then `git pull .` merging
// the fetched ref in the plain environment. Every ssh option has to arrive as
// one word (the ProxyCommand and a known_hosts path both carry spaces), the
// user has to be the one the server routes by, and what the box prints has to
// reach the terminal escaped.
func TestPullFetchesThroughTheBoxsSSHAndMergesWithout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in ssh is a shell script")
	}
	dir := t.TempDir()
	gitEnv := []string{
		"GIT_CONFIG_GLOBAL=" + filepath.Join(dir, "gitconfig"), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	}
	git := func(in string, args ...string) string {
		t.Helper()
		c := exec.CommandContext(t.Context(), "git", args...)
		c.Dir = in
		c.Env = append(os.Environ(), gitEnv...)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	box := filepath.Join(dir, "box")
	host := filepath.Join(dir, "host")
	for _, d := range []string{box, host} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(box, "init", "-q", "-b", "main")
	git(box, "commit", "-q", "--allow-empty", "-m", "base")
	git(host, "init", "-q", "-b", "main")
	git(host, "pull", "-q", box, "main")
	git(box, "switch", "-q", "-c", "agent-work")
	git(box, "commit", "-q", "--allow-empty", "-m", "from the box")

	logFile := filepath.Join(dir, "ssh.log")
	fakeSSH := filepath.Join(dir, "fake ssh")
	// The box also writes an escape sequence to the terminal on its way.
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done >> '" + logFile + "'\n" +
		"printf '\\033]52;c;cm0gLXJmIH4=\\007hello\\n' >&2\n" +
		"for last; do :; done\nexec sh -c \"$last\"\n"
	if err := os.WriteFile(fakeSSH, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	sandboxID := "sbx_0123456789abcdef"
	options := append([]string{"-l", sandboxID}, sshClientOptions("/state/id", filepath.Join(dir, "known hosts"), "prj_1.discobox.internal",
		`'/usr/local/bin/discobox' --server 'iroh://abc?addr=192.0.2.7%3A11204' admin ssh-proxy`)...)
	var stdout, stderr strings.Builder
	from := pullFromBox{
		url:     tools.Remote{Host: sshClientHost(sandboxID), Workdir: box}.GitURL(),
		env:     append(append(os.Environ(), gitEnv...), "GIT_SSH_COMMAND="+gitSSHCommand(fakeSSH, options), "GIT_SSH_VARIANT=ssh"),
		noHooks: t.TempDir(),
		stdout:  &stdout,
		stderr:  &stderr,
	}
	t.Chdir(host)
	ctx := t.Context()

	branch, err := from.checkedOutBranch(ctx)
	if err != nil {
		t.Fatalf("checked-out branch: %v\n%s", err, stderr.String())
	}
	if branch != "agent-work" {
		t.Fatalf("branch = %q, want the box's checked-out branch", branch)
	}
	ref := pullTrackingRef(sandboxID, branch)
	if err := from.fetch(ctx, []string{"+refs/heads/" + branch + ":" + ref}); err != nil {
		t.Fatalf("fetch: %v\n%s", err, stderr.String())
	}
	if strings.Contains(stderr.String(), "\x1b") || strings.Contains(stderr.String(), "\a") {
		t.Fatalf("the box's escape sequence reached the terminal raw: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), `\x1b]52`) {
		t.Fatalf("the box's output should arrive escaped: %q", stderr.String())
	}
	git(host, "pull", "-q", "--ff-only", ".", ref)
	if got := git(host, "log", "-1", "--format=%s"); got != "from the box" {
		t.Fatalf("host HEAD is %q, want the box's commit", got)
	}
	if remotes := git(host, "remote"); remotes != "" {
		t.Fatalf("pull added a remote: %q", remotes)
	}

	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n")
	for _, want := range append(options, sshClientHost(sandboxID)) {
		if !slices.Contains(words, want) {
			t.Fatalf("ssh was not given %q as one word: %q", want, words)
		}
	}
}

// TestTerminalSafeWriterKeepsARuneSplitAcrossWrites: a write can end inside a
// rune, which is carried rather than escaped as invalid bytes, and Flush
// escapes one that never completes.
func TestTerminalSafeWriterKeepsARuneSplitAcrossWrites(t *testing.T) {
	var out strings.Builder
	w := &terminalSafeWriter{dst: &out, keep: func(r rune) bool { return r == '\r' }}
	snow := []byte("☃")
	for _, chunk := range [][]byte{[]byte("a\r\x1b"), snow[:1], snow[1:], []byte("b"), snow[:2]} {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), `a`+"\r"+`\x1b☃b\xe2\x98`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestCheckPulledTextRefusesWhatGitPullWouldPrintRaw: git pull prints a
// merged path (Auto-merging, CONFLICT), quotes a checked-out .gitattributes
// value in its errors, and can quote a new commit's subject, all written in
// the box. Each holding a terminal control is refused before the merge.
// Ordinary text passes, a no-break space, an emoji joiner and a Windows
// message's \r\n included, and so does a path the host already has: only
// what the box brings is judged.
func TestCheckPulledTextRefusesWhatGitPullWouldPrintRaw(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hostile names are ones Windows refuses to create")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, kv := range [][2]string{{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.com"}, {"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.com"}} {
		t.Setenv(kv[0], kv[1])
	}
	t.Chdir(dir)
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The host already holds a path with an escape in it; it is the
	// host's, and must not block every pull from then on.
	git("init", "-q", "-b", "main")
	write("old\x1b[0m.txt", "x")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	branch := func(name, message string, files map[string]string) {
		t.Helper()
		git("switch", "-q", "-c", name, "main")
		for file, content := range files {
			write(file, content)
		}
		git("add", "-A")
		git("commit", "-q", "--allow-empty", "-m", message)
		git("switch", "-q", "main")
	}
	branch("fine", "windows\r\nmessage 👩\u200d💻", map[string]string{"a\u00a0b.txt": "x", "👩\u200d💻.txt": "x", ".gitattributes": "*.txt text\n"})
	branch("bad-attributes-case", "plain", map[string]string{"d/.GITATTRIBUTES": "*.txt working-tree-encoding=X\u009d52;c;x\u009c\n"})
	branch("bad-message", "subject \x1b]52;c;cm0gLXJm\a", nil)
	branch("bad-path", "plain", map[string]string{"evil\x1b]0;x\a.txt": "x"})
	branch("bad-attributes", "plain", map[string]string{"sub/.gitattributes": "f.txt working-tree-encoding=X\u009d52;c;x\u009c\n"})
	// The host commits a path of its own after the box branched off: that
	// is the host's too, and a diff against HEAD rather than the merge base
	// would hand it to the box.
	write("later\x1b[0m.txt", "x")
	git("add", "-A")
	git("commit", "-q", "-m", "host work")
	// Run from a subdirectory with diff.relative on, which narrows a porcelain
	// diff to the directory the user stands in.
	git("config", "diff.relative", "true")
	if err := os.Mkdir("sub-here", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "sub-here"))
	ctx := t.Context()

	if err := checkPulledText(ctx, []string{"refs/heads/fine"}); err != nil {
		t.Fatalf("an ordinary branch was refused: %v", err)
	}
	for ref, want := range map[string]string{"bad-message": "message", "bad-path": "path", "bad-attributes": ".gitattributes", "bad-attributes-case": ".GITATTRIBUTES"} {
		if err := checkPulledText(ctx, []string{"refs/heads/" + ref}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error = %v, want it refused naming %q", ref, err, want)
		}
	}
}

// TestTerminalControlIsNarrowerThanTerminalSafe: what is refused is what a
// terminal acts on, not everything escaped for display.
func TestTerminalControlIsNarrowerThanTerminalSafe(t *testing.T) {
	for _, ok := range []string{"plain", "a\u00a0b", "👩\u200d💻", "soft\u00adhyphen", "\ufeffbom", "latin1 \xe9t\xe9"} {
		if terminalControl(ok, nil) {
			t.Fatalf("%q refused", ok)
		}
	}
	for _, bad := range []string{"\x1b[2J", "bell\a", "del\x7f", "c1 \u009b", "raw \x9b", "bidi \u202e", "isolate \u2066", "line\nbreak"} {
		if !terminalControl(bad, nil) {
			t.Fatalf("%q taken", bad)
		}
	}
	if terminalControl("line\n\ttab", isLayoutRune) {
		t.Fatal("keep should allow layout")
	}
}

// TestGitReadsAsConfigMatchesWhatADiskWouldOpen: the attribute and module
// files are found by every name a case-insensitive, HFS+ or NTFS disk opens
// as them.
func TestGitReadsAsConfigMatchesWhatADiskWouldOpen(t *testing.T) {
	for _, name := range []string{".gitattributes", ".GITATTRIBUTES", ".gitmodules", ".GitModules", ".git\u200cattributes", ".gitmodules. ", "GITATT~1", "gi7eba~4"} {
		if !gitReadsAsConfig(name) {
			t.Fatalf("%q not matched", name)
		}
	}
	for _, name := range []string{"gitattributes", ".gitignore", "x.gitattributes", "README"} {
		if gitReadsAsConfig(name) {
			t.Fatalf("%q matched", name)
		}
	}
}

// TestPullQuietReadsGitsSpellings: progress is not asked for when git pull
// was told to be quiet, however it was spelled.
func TestPullQuietReadsGitsSpellings(t *testing.T) {
	for _, options := range [][]string{{"-q"}, {"--quiet"}, {"--no-progress"}, {"-vq"}, {"--rebase", "-q"}} {
		if !pullQuiet(options) {
			t.Fatalf("%v: not quiet", options)
		}
	}
	for _, options := range [][]string{nil, {"-v"}, {"-Xq"}, {"-s", "q"}, {"--rebase"}} {
		if pullQuiet(options) {
			t.Fatalf("%v: quiet", options)
		}
	}
}

// TestCheckPullBranchHoldsBothNamesToGitsRule: the box reports its own
// branch, so its name is checked as a typed one is.
func TestCheckPullBranchHoldsBothNamesToGitsRule(t *testing.T) {
	ctx := t.Context()
	for _, ok := range []string{"main", "agent/work-1"} {
		if err := checkPullBranch(ctx, ok); err != nil {
			t.Fatalf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"a..b", "*", "x\x1b[2J", "-x", "a b"} {
		if err := checkPullBranch(ctx, bad); err == nil {
			t.Fatalf("%q was taken as a branch", bad)
		}
	}
}
