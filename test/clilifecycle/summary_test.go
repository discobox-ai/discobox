package clilifecycle

import (
	"cmp"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

type outcome int

const (
	passed outcome = iota
	failed
	skipped
	notRun
	outcomes // How many there are.
)

type result struct {
	script  script
	outcome outcome
	// log is a failed test's log, or why a test was skipped.
	log string
}

// results are what the run's tests came to, collected as they finish.
type results struct {
	mu   sync.Mutex
	list []result
}

func (r *results) add(s script, o outcome, log string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, result{script: s, outcome: o, log: log})
}

// report prints the totals and writes them, with each failed test's log, to
// the file summaryEnv names.
func (r *results) report(t *testing.T) {
	t.Helper()
	totals, page := r.render()
	fmt.Println(totals)
	if path := os.Getenv(summaryEnv); path != "" {
		if err := os.WriteFile(path, []byte(page), 0o600); err != nil {
			t.Errorf("write the summary: %v", err)
		}
	}
}

func (r *results) render() (totals, page string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	byCommand := map[string]*[outcomes]int{}
	var sum [outcomes]int
	for _, res := range r.list {
		if byCommand[res.script.command] == nil {
			byCommand[res.script.command] = &[outcomes]int{}
		}
		byCommand[res.script.command][res.outcome]++
		sum[res.outcome]++
	}
	totals = fmt.Sprintf("%d tests: %d passed, %d failed, %d skipped, %d not run", len(r.list), sum[passed], sum[failed], sum[skipped], sum[notRun])

	var b strings.Builder
	fmt.Fprintf(&b, "## CLI lifecycle tests\n\n**%s**\n\n| Command | Passed | Failed | Skipped | Not run |\n|---|---|---|---|---|\n", totals)
	for _, command := range lifecycleCommands {
		if n := byCommand[command]; n != nil {
			fmt.Fprintf(&b, "| `discobox %s` | %d | %d | %d | %d |\n", command, n[passed], n[failed], n[skipped], n[notRun])
		}
	}
	list := slices.Clone(r.list)
	slices.SortFunc(list, func(a, b result) int {
		return cmp.Or(
			cmp.Compare(slices.Index(lifecycleCommands, a.script.command), slices.Index(lifecycleCommands, b.script.command)),
			cmp.Compare(a.script.path, b.script.path))
	})
	for _, res := range list {
		if res.outcome == failed {
			// Indented rather than fenced: a log can hold a fence of its own.
			fmt.Fprintf(&b, "\n### Failed: `discobox %s`: %s\n\n%s\n", res.script.command, res.script.name, indent(tail(res.log, 60)))
		}
	}
	b.WriteString("\n<details><summary>Every test</summary>\n\n")
	mark := [outcomes]string{passed: "passed", failed: "**failed**", skipped: "skipped", notRun: "not run"}
	for _, res := range list {
		fmt.Fprintf(&b, "- `%s`: %s %s", res.script.command, res.script.name, mark[res.outcome])
		if res.outcome == skipped {
			fmt.Fprintf(&b, ": %s", res.log)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n</details>\n")
	return totals, b.String()
}

func tail(text string, lines int) string {
	all := strings.Split(strings.TrimRight(text, "\n"), "\n")
	return strings.Join(all[max(0, len(all)-lines):], "\n")
}

func TestTheSummaryCountsEachTestAndShowsAFailuresLog(t *testing.T) {
	r := &results{}
	r.add(script{command: "stop", name: "Stopping a box ends it.", path: "a"}, passed, "quiet")
	r.add(script{command: "run", name: "A box is made.", path: "b"}, failed, "want: 1\n got: 2\n")
	r.add(script{command: "stop", name: "Stopping twice is fine.", path: "c"}, notRun, "")
	r.add(script{command: "stop", name: "Stopping waits.", path: "d"}, skipped, "known bug #1")
	totals, page := r.render()
	if want := "4 tests: 1 passed, 1 failed, 1 skipped, 1 not run"; totals != want {
		t.Errorf("totals = %q, want %q", totals, want)
	}
	for _, want := range []string{
		totals,
		"| `discobox run` | 0 | 1 | 0 | 0 |\n| `discobox stop` | 1 | 0 | 1 | 1 |\n",
		"### Failed: `discobox run`: A box is made.\n\n    want: 1\n     got: 2\n",
		"- `stop`: Stopping waits. skipped: known bug #1\n",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the summary lacks %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "quiet") {
		t.Errorf("the summary shows a passing test's log:\n%s", page)
	}
}
