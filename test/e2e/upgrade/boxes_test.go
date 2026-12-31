package upgrade

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

const (
	// harness is what the boxes run. It is signed in with a login that works
	// nowhere, and no test calls its model.
	harness = "codex"
	// commandLimit bounds one CLI call, and waitLimit one wait.
	commandLimit = 2 * time.Minute
	waitLimit    = 2 * time.Minute
	// readyLimit bounds the wait for a box that installs its tools, which it
	// downloads.
	readyLimit = 8 * time.Minute
)

// box is one of the run's boxes.
type box struct {
	n    int
	name string
	pool *pool
	id   string
	// container is the box's container as it was when it was last recorded.
	container container
	// files are the files that must not change, by path, with their content.
	files map[string]string
	// usable says that the box was running when it was last checked.
	usable bool
}

var boxesCheck = check{
	setupName:  "A box is made in the pool and becomes ready",
	verifyName: "A box is still running in the container recorded for it, which has not restarted since",
	about:      "box",
	setup: func(b *box) error {
		skills, err := writeSkill(b.name)
		if err != nil {
			return err
		}
		if err := b.create("--skills", skills); err != nil {
			return err
		}
		// Not only running: until its tools are installed, Codex has not
		// started, and has not written the settings that settingsCheck edits.
		return b.waitReady(readyLimit)
	},
	verify: func(b *box) error {
		if !b.usable {
			// Its restart failed, and has said so.
			return notUsable{fmt.Sprintf("box %d is not running", b.n)}
		}
		b.usable = false
		if err := b.waitReady(waitLimit); err != nil {
			return err
		}
		now, err := b.find()
		if err != nil {
			return err
		}
		var problems []error
		if now.ID != b.container.ID {
			problems = append(problems, fmt.Errorf("the box's container = %s, want %s, the one recorded", now.ID, b.container.ID))
		}
		if now.State.StartedAt != b.container.State.StartedAt {
			problems = append(problems, fmt.Errorf("the box's container started at %s, want %s, as recorded", now.State.StartedAt, b.container.State.StartedAt))
		}
		return errors.Join(problems...)
	},
}

// create makes the box in its pool.
func (b *box) create(args ...string) error {
	var err error
	b.id, err = create(append([]string{"admin", "box", "create", "--name", b.name, "--pool", b.pool.id, "--harness", harness}, args...)...)
	if err != nil {
		return err
	}
	suite.mu.Lock()
	defer suite.mu.Unlock()
	suite.made = append(suite.made, b)
	return nil
}

func (b *box) waitReady(limit time.Duration) error {
	err := poll(limit, "the box "+b.id, "ready", func() (string, error) {
		state, _, err := suite.cli.Readiness(b.id)
		return state, err
	})
	b.usable = err == nil
	return err
}

func (b *box) displayState() (string, error) {
	var now struct{ Runtime struct{ DisplayState string } }
	err := getJSON(&now, "admin", "box", "get", b.id)
	return now.Runtime.DisplayState, err
}

// find is the box's container as it is now. The build of a pool's snapshot runs
// in a container with the pool's label and no box's.
func (b *box) find() (container, error) {
	return findContainer("label=discobox.sandbox_id=" + b.id)
}

// exec runs a shell script in the box, with args as its $1 and on, and returns
// its stdout.
func (b *box) exec(stdin, script string, args ...string) (string, error) {
	return call(stdin, append([]string{"exec", b.id, "--", "sh", "-c", script, "sh"}, args...)...)
}

// inHome turns a path that starts with ~/ in $1 into the file $f.
const inHome = `case "$1" in "~/"*) f="$HOME/${1#"~/"}" ;; *) f="$1" ;; esac; `

// errMissing is what read returns for a file that is not there.
var errMissing = errors.New("the file is missing")

// read returns a file of the box.
func (b *box) read(path string) (string, error) {
	const found = "found:"
	out, err := b.exec("", inHome+`if [ -e "$f" ]; then printf found: && cat "$f"; fi`, path)
	if err != nil {
		return "", err
	}
	content, ok := strings.CutPrefix(out, found)
	if !ok {
		return "", errMissing
	}
	return content, nil
}

// write writes a file in the box, checks that it can be read back, and keeps
// its content for unchanged.
func (b *box) write(path, content string) error {
	if _, err := b.exec(content, inHome+`mkdir -p "$(dirname "$f")" && cat > "$f"`, path); err != nil {
		return err
	}
	b.files[path] = content
	return b.unchanged(path)
}

// unchanged checks a file against the content that was recorded for it.
func (b *box) unchanged(path string) error {
	want, ok := b.files[path]
	if !ok {
		return fmt.Errorf("%s was not recorded before the upgrade", path)
	}
	got, err := b.read(path)
	if errors.Is(err, errMissing) {
		return fmt.Errorf("%s is missing, want %q", path, want)
	}
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s = %q, want %q", path, got, want)
	}
	return nil
}

// call runs the CLI, which must exit with 0, logs it, and returns its stdout.
func call(stdin string, args ...string) (string, error) {
	return callWith(suite.cli, testcli.Call{Stdin: stdin, Limit: commandLimit}, args...)
}

func callWith(cli testcli.Client, how testcli.Call, args ...string) (string, error) {
	stdout, stderr, code, err := cli.Exec(how, args...)
	if err == nil && code != 0 {
		err = fmt.Errorf("discobox %q: exit code = %d, want 0: %s", args, code, lastLines(stderr, 20))
	}
	logCommand(fmt.Sprintf("discobox %q", args), stdout, stderr, err)
	return stdout, err
}

// lastLines is the end of a command's output, where its error is. Before that,
// a download may have printed a line for each second. commands.log has it all.
func lastLines(output string, most int) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if left := len(lines) - most; left > 0 {
		return fmt.Sprintf("(%d more lines in commands.log)\n%s", left, strings.Join(lines[left:], "\n"))
	}
	return strings.Join(lines, "\n")
}

// run is call for a command whose output does not matter.
func run(args ...string) error {
	_, err := call("", args...)
	return err
}

// getJSON runs the CLI with -o json and decodes what it prints into v. It is
// for commands that only read, which the waits repeat, so they are not in
// commands.log.
func getJSON(v any, args ...string) error {
	out, err := suite.cli.Output(append([]string{"-o", "json"}, args...)...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("discobox %q printed %q, want JSON: %w", args, out, err)
	}
	return nil
}

// create runs a CLI command that makes something, and returns its ID.
func create(args ...string) (string, error) {
	out, err := call("", append([]string{"-o", "json"}, args...)...)
	if err != nil {
		return "", err
	}
	return madeID(out)
}

// madeID is the ID in what the server says of something it just made.
func madeID(answer string) (string, error) {
	var made struct{ ID string }
	if err := json.Unmarshal([]byte(answer), &made); err != nil {
		return "", fmt.Errorf("the answer %q is not JSON: %w", answer, err)
	}
	if made.ID == "" {
		return "", fmt.Errorf("the answer %q has no ID", answer)
	}
	return made.ID, nil
}
