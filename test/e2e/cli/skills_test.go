package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// builtinSkills are the skills every box has.
var builtinSkills = []string{"discobox", "discobox-access", "discobox-monitor", "discobox-review"}

// skillVersion is one skill in what `skills ls -o json` prints.
type skillVersion struct {
	SourceID string `json:"sourceId"`
	Commit   string `json:"commit"`
	Digest   string `json:"digest"`
}

// skillsJSON is what `skills ls -o json` prints.
type skillsJSON struct {
	DesiredRevision int                     `json:"desiredRevision"`
	AppliedRevision int                     `json:"appliedRevision"`
	Application     string                  `json:"application"`
	Installed       map[string]skillVersion `json:"installed"`
	Desired         map[string]skillVersion `json:"desired"`
	Sources         map[string]skillVersion `json:"sources"`
}

func TestSkills(t *testing.T) {
	t.Parallel()
	t.Run("Listing a new box's skills shows the ones every box has", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		waitSkills(t, id, 0, "")
	})

	t.Run("Setting skills installs them, and adding more keeps the ones there", func(t *testing.T) {
		t.Parallel()
		one, two := newSkills(t, "alpha", "beta"), newSkills(t, "gamma")
		id := newBox(t)
		changeSkills(t, 1, "set", id, "--skills", one)
		waitSkills(t, id, 1, "local", "skagent-alpha", "skagent-beta")
		changeSkills(t, 2, "add", id, "--skills", two)
		waitSkills(t, id, 2, "local", "skagent-alpha", "skagent-beta", "skagent-gamma")
	})

	t.Run("Setting skills again replaces the ones set before, and rm removes one", func(t *testing.T) {
		t.Parallel()
		one, two := newSkills(t, "alpha", "beta"), newSkills(t, "gamma")
		id := newBox(t)
		changeSkills(t, 1, "set", id, "--skills", one)
		waitSkills(t, id, 1, "local", "skagent-alpha", "skagent-beta")
		changeSkills(t, 2, "set", id, "--skills", two)
		waitSkills(t, id, 2, "local", "skagent-gamma")
		changeSkills(t, 3, "rm", id, "skagent-gamma")
		waitSkills(t, id, 3, "")
	})

	t.Run("Following a source and then syncing it updates the skill that changed", func(t *testing.T) {
		t.Parallel()
		dir := newSkills(t, "alpha", "beta")
		id := newBox(t)
		changeSkills(t, 1, "follow", id, "--skills", dir)
		waitSkills(t, id, 1, "followed", "skagent-alpha", "skagent-beta")
		before := listSkills(t, id)

		writeSkill(t, dir, "alpha", "Edited.")
		changeSkills(t, 2, "sync", id, "--skills", dir)
		waitSkills(t, id, 2, "followed", "skagent-alpha", "skagent-beta")
		after := listSkills(t, id)
		if got := after.Installed["skagent-alpha"].Digest; got == before.Installed["skagent-alpha"].Digest {
			t.Fatalf("digest of the edited skill = %q before and after, want it to change", got)
		}
		if got, want := after.Installed["skagent-beta"].Digest, before.Installed["skagent-beta"].Digest; got != want {
			t.Fatalf("digest of the other skill = %q, want it to stay %q", got, want)
		}
		if out := run(t, "exec", id, "--", "sh", "-c", "cat ~/.claude/skills/skagent-alpha/SKILL.md"); !strings.HasSuffix(out, "\nEdited.\n") {
			t.Fatalf("SKILL.md in the box = %q, want it to end with the edit", out)
		}
		if after.DesiredRevision != 2 || after.AppliedRevision != 2 || after.Application != "applied" {
			t.Fatalf("desired %d, applied %d, %q, want 2, 2 and %q", after.DesiredRevision, after.AppliedRevision, after.Application, "applied")
		}
		if got, want := after.Desired["skagent-alpha"], after.Installed["skagent-alpha"]; got != want {
			t.Fatalf("desired version = %+v, want the installed one, %+v", got, want)
		}
		if _, ok := after.Sources["followed"]; !ok || len(after.Sources) != 1 {
			t.Fatalf("sources = %v, want the followed one alone", after.Sources)
		}
	})

	t.Run("Syncing skills that a box was made with is refused, since it follows no source", func(t *testing.T) {
		t.Parallel()
		dir := newSkills(t, "alpha", "beta")
		res := createBox(t, "", "-H", "shell", "--name", boxName(t, "box"), "--skills", dir, "--no-source", "--", "hello")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		id := printedBox(t, res.stdout)
		waitReady(t, id)
		// The box does not say where the skills it was made with came from. The
		// list is what the box last reported, so it can lag behind the box.
		p := me(t)
		wait(t, id, "skagent-alpha unknown unknown installed\nskagent-beta unknown unknown installed\n", func() (string, error) {
			out, err := p.Output("skills", "ls", id)
			var made strings.Builder
			for line := range strings.Lines(skillsTable(out)) {
				if strings.HasPrefix(line, "skagent-") {
					made.WriteString(line)
				}
			}
			return made.String(), err
		})
		res = try(t, "skills", "sync", id, "--skills", dir)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "does not follow"; !strings.Contains(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to contain %q", res.stderr, want)
		}
	})

	t.Run("Setting skills without --skills, or from a directory that does not exist, is refused", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		checkRefused(t, try(t, "skills", "set", id), "required flag(s) \"skills\" not set\n")
		dir := t.TempDir()
		missing := filepath.Join(dir, "nosuchdir")
		checkRefused(t, tryIn(t, dir, "skills", "set", id, "--skills", "./nosuchdir"),
			fmt.Sprintf("--skills %s: open %s: no such file or directory\n", missing, missing))
		if got := listSkills(t, id).DesiredRevision; got != 0 {
			t.Fatalf("desired revision = %d, want 0", got)
		}
	})
}

// newSkills makes a directory with these skills, each called skagent-NAME.
func newSkills(t *testing.T, names ...string) string {
	t.Helper()
	me(t) // Skips the test before it does any work when there is no server.
	dir := t.TempDir()
	for _, name := range names {
		writeSkill(t, dir, name, "Do nothing.")
	}
	return dir
}

// writeSkill writes the skill skagent-NAME in dir with this text.
func writeSkill(t *testing.T, dir, name, text string) {
	t.Helper()
	folder := filepath.Join(dir, "skagent-"+name)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	skill := fmt.Sprintf("---\nname: skagent-%s\ndescription: The %s skill of a test.\n---\n\n%s\n", name, name, text)
	if err := os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte(skill), 0o600); err != nil {
		t.Fatal(err)
	}
}

// changeSkills runs one of the `discobox skills` commands that change a box's
// skills, and checks that it asks for this revision. The box applies it later.
func changeSkills(t *testing.T, revision int, args ...string) {
	t.Helper()
	if got, want := run(t, append([]string{"skills"}, args...)...), fmt.Sprintf("Desired revision %d, applied revision %d\n", revision, revision-1); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

// listSkills is what `skills ls -o json` prints.
func listSkills(t *testing.T, id string) skillsJSON {
	t.Helper()
	var listed skillsJSON
	parseJSON(t, run(t, "skills", "ls", "-o", "json", id), &listed)
	return listed
}

var skillDigest = regexp.MustCompile(`sha256:[0-9a-f]{64}`)

// skillsTable is what `skills ls` printed with one space between columns and
// DIGEST for each digest.
func skillsTable(out string) string {
	var table strings.Builder
	for line := range strings.Lines(skillDigest.ReplaceAllString(out, "DIGEST")) {
		table.WriteString(strings.Join(strings.Fields(line), " ") + "\n")
	}
	return table.String()
}

// waitSkills waits until `discobox skills ls` says that the box has applied
// this revision and lists the skills every box has and then these, from the
// source. It then checks that the box has the same ones in both the folders an
// agent reads.
func waitSkills(t *testing.T, id string, revision int, source string, names ...string) {
	t.Helper()
	var want strings.Builder
	fmt.Fprintf(&want, "Desired revision %d, applied revision %d (applied)\nSKILL SOURCE VERSION STATE\n", revision, revision)
	for _, name := range builtinSkills {
		fmt.Fprintf(&want, "%s unknown unknown installed\n", name)
	}
	for _, name := range names {
		fmt.Fprintf(&want, "%s %s DIGEST installed\n", name, source)
	}
	p := me(t)
	wait(t, id, want.String(), func() (string, error) {
		out, err := p.Output("skills", "ls", id)
		return skillsTable(out), err
	})
	installed := rows(slices.Concat(builtinSkills, names)...)
	for _, folder := range []string{"~/.claude/skills", "~/.agents/skills"} {
		if got := run(t, "exec", id, "--", "sh", "-c", "ls "+folder); got != installed {
			t.Fatalf("%s in the box = %q, want %q", folder, got, installed)
		}
	}
}
