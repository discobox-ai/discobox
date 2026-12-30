package cli

import (
	"cmp"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"
)

type outcome int

const (
	passed outcome = iota
	failed
	skipped
	notRun
	outcomes // How many there are.
)

// tested is what became of one test.
type tested struct {
	// command is what the test covers, `send-key` for TestSendKey, and
	// sentence is the test's name.
	command, sentence string
	outcome           outcome
}

// results are what the run's tests came to, collected as they finish.
type results struct {
	mu   sync.Mutex
	list []tested
}

// add records the outcome of the test go test calls name.
func (r *results) add(name string, o outcome) {
	function, sentence, _ := strings.Cut(name, "/")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, tested{
		command: commandOf(function),
		// go test writes a name's spaces as underscores.
		sentence: strings.ReplaceAll(sentence, "_", " "),
		outcome:  o,
	})
}

// commandOf is the command a test function covers: `send-key` for TestSendKey.
func commandOf(function string) string {
	var command strings.Builder
	for i, r := range strings.TrimPrefix(function, "Test") {
		if i > 0 && unicode.IsUpper(r) {
			command.WriteByte('-')
		}
		command.WriteRune(unicode.ToLower(r))
	}
	return command.String()
}

// report prints the totals and writes them to the file summaryEnv names. What
// a failed test logged and why one was skipped are not here, since a test can't
// read its own log: ci.py adds them from go test's output.
func (r *results) report() error {
	totals, page := r.render()
	fmt.Println(totals)
	if path := os.Getenv(summaryEnv); path != "" {
		if err := os.WriteFile(path, []byte(page), 0o600); err != nil {
			return fmt.Errorf("write the summary: %w", err)
		}
	}
	return nil
}

func (r *results) render() (totals, page string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := slices.Clone(r.list)
	slices.SortFunc(list, func(a, b tested) int {
		return cmp.Or(cmp.Compare(a.command, b.command), cmp.Compare(a.sentence, b.sentence))
	})
	var commands []string
	byCommand := map[string]*[outcomes]int{}
	var sum [outcomes]int
	for _, res := range list {
		if byCommand[res.command] == nil {
			byCommand[res.command] = &[outcomes]int{}
			commands = append(commands, res.command)
		}
		byCommand[res.command][res.outcome]++
		sum[res.outcome]++
	}
	totals = fmt.Sprintf("%d tests: %d passed, %d failed, %d skipped, %d not run", len(list), sum[passed], sum[failed], sum[skipped], sum[notRun])

	var b strings.Builder
	fmt.Fprintf(&b, "**%s**\n\n| Command | Passed | Failed | Skipped | Not run |\n|---|---|---|---|---|\n", totals)
	for _, command := range commands {
		n := byCommand[command]
		fmt.Fprintf(&b, "| `discobox %s` | %d | %d | %d | %d |\n", command, n[passed], n[failed], n[skipped], n[notRun])
	}
	b.WriteString("\n<details><summary>Every test</summary>\n\n")
	mark := [outcomes]string{passed: "passed", failed: "**failed**", skipped: "skipped", notRun: "not run"}
	for _, res := range list {
		fmt.Fprintf(&b, "- `%s`: %s: %s\n", res.command, res.sentence, mark[res.outcome])
	}
	b.WriteString("\n</details>\n")
	return totals, b.String()
}

func TestTheSummaryCountsAndNamesEachTest(t *testing.T) {
	r := &results{}
	r.add("TestStop/Stopping_a_box_ends_it", passed)
	r.add("TestRun/A_box_is_made", failed)
	r.add("TestStop/Stopping_twice_is_fine", notRun)
	r.add("TestStop/Stopping_a_box_waits", skipped)
	r.add("TestSendKey/Sending_a_key_presses_it", passed)
	totals, page := r.render()
	if want := "5 tests: 2 passed, 1 failed, 1 skipped, 1 not run"; totals != want {
		t.Errorf("totals = %q, want %q", totals, want)
	}
	for _, want := range []string{
		totals,
		"| `discobox run` | 0 | 1 | 0 | 0 |\n| `discobox send-key` | 1 | 0 | 0 | 0 |\n| `discobox stop` | 1 | 0 | 1 | 1 |\n",
		"- `run`: A box is made: **failed**\n",
		"- `stop`: Stopping a box waits: skipped\n",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page = %q, want it to contain %q", page, want)
		}
	}
}
