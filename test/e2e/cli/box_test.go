package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	// noBox is a name no box has, and noBoxError what a command says about it.
	noBox      = "nosuchbox-zz9"
	noBoxError = "no discobox named \"nosuchbox-zz9\"; run `discobox ls` to see them, or write the discobox ID\n"

	// noShortID is written as the start of a box's ID can be, but no box has
	// that ID or name. noShortIDError is what a command says about it.
	noShortID      = "nosuchbox"
	noShortIDError = "no discobox for \"nosuchbox\": none is named that, and no discobox ID matches short ID \"nosuchbox\"\n"
)

// newBox makes a box called boxName(t, "box"), waits until it can be used, and
// returns its ID. The test's cleanup deletes it.
func newBox(t *testing.T) string {
	t.Helper()
	return newNamedBox(t, "box")
}

// newNamedBox is newBox for a box called boxName(t, name), for a test that has
// more than one.
func newNamedBox(t *testing.T, name string) string {
	t.Helper()
	res := createBox(t, "", "-H", "shell", "--no-source", "--name", boxName(t, name), "--", "hello")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0", res.code)
	}
	id := printedBox(t, res.stdout)
	waitReady(t, id)
	return id
}

// createBox runs `discobox run -d` from dir with the test's cleanup tag and
// args, and returns what it did. Every box is made through it, except one that is
// made from inside another box: newChild makes that one, and adds the tag itself.
func createBox(t *testing.T, dir string, args ...string) result {
	t.Helper()
	return invoke(t, call{dir: dir, makesBox: true}, append([]string{"run", "-d", "--tag", me(t).tag}, args...)...)
}

// printedBox is the ID in the one row of the table `discobox run -d` prints.
func printedBox(t *testing.T, out string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[1], "sbx_") {
		t.Fatalf("stdout = %q, want a heading and the new box's row", out)
	}
	return strings.Fields(lines[1])[0]
}

// boxName is a name for a box that no other test uses.
func boxName(t *testing.T, name string) string {
	t.Helper()
	return me(t).name + "-" + name
}

// list runs `discobox ls` with args for the test's own boxes alone.
func list(t *testing.T, args ...string) string {
	t.Helper()
	return run(t, append([]string{"ls", "--tag", me(t).tag}, args...)...)
}

// waitState waits until `discobox ls` shows the box in the state.
func waitState(t *testing.T, id, want string) {
	t.Helper()
	waitColumn(t, id, "STATE", want)
}

// waitColumn waits until `discobox ls --archived` shows want in the box's row,
// in the column of that name.
func waitColumn(t *testing.T, id, column, want string) {
	t.Helper()
	p := me(t)
	wait(t, id, column+" "+want, func() (string, error) {
		out, err := p.output("ls", "--archived", "--tag", p.tag)
		if err != nil {
			return "", err
		}
		value, err := tableCell(out, id, column)
		if errors.Is(err, errNotListed) {
			return err.Error(), nil
		}
		return column + " " + value, err
	})
}

// waitReady waits until the box is running and its agent says it can be used:
// a box can be listed as running, and then as starting again, before that
// (#2941). Tools a box installs in the background may still be on their way.
//
// It is for a new box. One that was stopped keeps what its agent last said, so
// this can pass before the next boot has said anything: use waitRestarted.
func waitReady(t *testing.T, id string) {
	t.Helper()
	p := me(t)
	wait(t, id, "ready", func() (string, error) {
		state, _, err := p.readiness(id)
		return state, err
	})
}

// bootOf is what tells this boot of the box from its next one.
func bootOf(t *testing.T, id string) string {
	t.Helper()
	_, boot, err := me(t).readiness(id)
	if err != nil {
		t.Fatal(err)
	}
	if boot == "" {
		t.Fatalf("box %s does not say when it booted", id)
	}
	return boot
}

// waitRestarted is waitReady for a box that is no longer in the boot that
// bootOf returned.
func waitRestarted(t *testing.T, id, before string) {
	t.Helper()
	p := me(t)
	wait(t, id, "ready", func() (string, error) {
		state, boot, err := p.readiness(id)
		if boot == before {
			state = "not restarted yet"
		}
		return state, err
	})
}

// wait polls look until it returns want. An error from look fails the test: a
// box that is not there yet, or not as wanted yet, is a value and not an error.
func wait(t *testing.T, id, want string, look func() (string, error)) {
	t.Helper()
	var got string
	for end := time.Now().Add(waitLimit); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		checkTime(t, me(t))
		var err error
		if got, err = look(); err != nil {
			t.Fatalf("waiting for box %s to be %q: %v", id, want, err)
		}
		if got == want {
			return
		}
	}
	t.Fatalf("box %s after %s = %q, want %q", id, waitLimit, got, want)
}

// readiness is "ready", or how far the box has got, and when it started
// provisioning, which it does once each boot.
func (c client) readiness(id string) (state, boot string, err error) {
	out, err := c.output("-o", "json", "admin", "box", "get", id)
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

// boxState is the box's STATE in out, the table `discobox ls` printed.
func boxState(t *testing.T, out, id string) string {
	t.Helper()
	return cell(t, out, id, "STATE")
}

// cell is what table, which a command printed, has in the row that starts with
// row, in the column of that name.
func cell(t *testing.T, table, row, column string) string {
	t.Helper()
	value, err := tableCell(table, row, column)
	if err != nil {
		t.Fatalf("%v in:\n%s", err, table)
	}
	return value
}

// errNotListed says that a table has no such row.
var errNotListed = errors.New("the table has no row")

// tableCell reads one cell of a table by the position of its heading, since a
// box's name can hold spaces. id is the row's first cell.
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
		return "", fmt.Errorf("the table has no %s column: %s", name, lines[0])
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
	return "", fmt.Errorf("%w: %s", errNotListed, id)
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
