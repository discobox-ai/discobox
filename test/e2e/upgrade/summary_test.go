package upgrade

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// publishSummary prints the summary, keeps it with the run's logs, and adds it
// to the summary page of a GitHub Actions run.
func publishSummary(cleanupErr error) error {
	page := summary(suite.from.version, suite.to.version, suite.notes, phases, cleanupErr)
	fmt.Println(page)
	err := os.WriteFile(filepath.Join(suite.dir, "summary.md"), []byte(page), 0o600)
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return err
	}
	file, openErr := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // The path GitHub gives.
	if openErr != nil {
		return errors.Join(err, openErr)
	}
	_, writeErr := file.WriteString(page)
	return errors.Join(err, writeErr, file.Close())
}

// summary is the versions, the notes, one line for each phase, and what failed,
// as Markdown.
func summary(from, to string, notes []string, phases []*phase, cleanupErr error) string {
	if from == "" {
		from = "the newest stable release"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Upgrade %s → %s\n\n", from, to)
	for _, note := range notes {
		fmt.Fprintf(&b, "%s\n\n", note)
	}
	for _, p := range phases {
		switch {
		case p.passed():
			fmt.Fprintf(&b, "- %s: ✅\n", p.name)
		case p.ran:
			fmt.Fprintf(&b, "- %s: ❌\n", p.name)
		default:
			why := p.skipped
			if why == "" {
				why = "it did not run"
			}
			fmt.Fprintf(&b, "- %s: ⏭️ skipped, %s\n", p.name, strings.ToLower(why[:1])+why[1:])
		}
		for _, f := range p.failures {
			fmt.Fprintf(&b, "  - %s:\n%s", f.test, block(f.err))
		}
	}
	if cleanupErr != nil {
		fmt.Fprintf(&b, "- Cleanup: ❌\n  - Everything the run made is deleted:\n%s", block(cleanupErr))
	}
	return b.String()
}

// block is an error as a code block in a nested list. A box's file can hold
// anything, so it is indented and not fenced. A very long line is cut, since
// GitHub drops a page over 1 MiB. The job's log has all of it.
func block(err error) string {
	const longest = 2000
	var b strings.Builder
	b.WriteString("\n")
	for line := range strings.Lines(err.Error()) {
		line = strings.TrimRight(line, "\n")
		if len(line) > longest {
			line = strings.ToValidUTF8(line[:longest], "") + " (cut here, whole in the job's log)"
		}
		fmt.Fprintf(&b, "        %s\n", line)
	}
	b.WriteString("\n")
	return b.String()
}

func TestTheSummaryShowsThePhasesAndWhatFailed(t *testing.T) {
	post := &phase{name: "Post-upgrade", ran: true, failures: []failure{{
		test: "A file written before the upgrade is still there with the same content (box 2)",
		err:  errors.New(`~/upgrade-marker.txt is missing, want "upgrade-marker-home"`),
	}}}
	got := summary("v0.20.0", "v0.21.0-rc.2", []string{"One mirror did not answer."}, []*phase{
		{name: "Pre-upgrade", ran: true},
		{name: "Upgrade", ran: true},
		post,
		{name: "Box upgrade", skipped: "Post-upgrade failed"},
	}, errors.New("pool stays"))
	want := `## Upgrade v0.20.0 → v0.21.0-rc.2

One mirror did not answer.

- Pre-upgrade: ✅
- Upgrade: ✅
- Post-upgrade: ❌
  - A file written before the upgrade is still there with the same content (box 2):

        ~/upgrade-marker.txt is missing, want "upgrade-marker-home"

- Box upgrade: ⏭️ skipped, post-upgrade failed
- Cleanup: ❌
  - Everything the run made is deleted:

        pool stays

`
	if got != want {
		t.Errorf("summary = %s\nwant %s", got, want)
	}
}
