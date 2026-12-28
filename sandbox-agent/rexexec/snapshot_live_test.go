//go:build linux

package rexexec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec/ghostsnp"
)

// The snapshot conformance suite: rex is not pinned, so this is where a
// release whose GHOSTSNP the agent no longer reads shows (ADR 26-12-08-817
// §7). Each case is drawn on one terminal of a real rex, its snapshot decoded
// and redrawn here, the redraw played on a second terminal of the same size,
// and the two held against each other as rex itself reads them.

// liveRex starts a rex server and returns a control client attached to a
// session of its own.
func liveRex(t *testing.T) (ctl *control, session, socket string) {
	t.Helper()
	binary := os.Getenv("DISCOBOX_TEST_REX")
	if binary == "" {
		t.Skip("set DISCOBOX_TEST_REX to a rex binary to run the live snapshot tests")
	}
	// Short: a Unix socket's path has about a hundred bytes.
	dir, err := os.MkdirTemp("", "rex")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket = filepath.Join(dir, "server.sock")
	var log bytes.Buffer
	server := exec.CommandContext(context.WithoutCancel(t.Context()), binary, "server", "run", //nolint:gosec // The binary under test, which the caller names.
		"--listen", "unix://"+socket, "--socket-mode", "0600",
		"--state-dir", filepath.Join(dir, "state"), "--restore=false", "--log-level", "warn")
	server.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_RUNTIME_DIR=" + dir, "SHELL=/bin/sh"}
	server.Dir = dir
	server.Stdout, server.Stderr = &log, &log
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = server.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(callTimeout):
			_ = server.Process.Kill()
			<-done
		}
		if t.Failed() {
			t.Logf("rex server log:\n%s", log.String())
		}
	})
	for deadline := time.Now().Add(callTimeout); ; time.Sleep(20 * time.Millisecond) {
		if ctl, err = dialControl(t.Context(), socket, nil); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rex did not come up: %v", err)
		}
	}
	t.Cleanup(ctl.close)
	var created struct {
		ID string `json:"session_id"`
	}
	if err := ctl.call(t.Context(), "session.create", map[string]any{"label": "snapshot"}, &created); err != nil {
		t.Fatal(err)
	}
	if err := ctl.call(t.Context(), "session.attach", map[string]any{"session_id": created.ID}, nil); err != nil {
		t.Fatal(err)
	}
	return ctl, created.ID, socket
}

const liveRows, liveCols = 12, 40

var draws atomic.Int64

// liveTerminal is a terminal that has been sent output, and what rex reads of
// it.
type liveTerminal struct {
	block      string
	vt         string
	modes      string
	rows, cols int
}

// draw opens a terminal, has its program write output, and waits for rex to
// have read all of it.
func draw(t *testing.T, ctl *control, session string, output []byte) liveTerminal {
	t.Helper()
	path := filepath.Join(t.TempDir(), "output")
	// A directory reported last says the rest has been read, a new one each
	// time: a redraw reports the one it redraws.
	mark := fmt.Sprintf("file://done/%d", draws.Add(1))
	done := "\x1b]7;" + mark + "\a"
	if err := os.WriteFile(path, append(append([]byte(nil), output...), done...), 0o600); err != nil {
		t.Fatal(err)
	}
	// Raw, so what is written is what the terminal reads.
	block, err := ctl.openTerminal(t.Context(), session, "live",
		[]string{"/bin/sh", "-c", "stty raw -echo; cat " + path + "; exec sleep 600"}, nil, liveRows, liveCols)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctl.closeBlock(context.WithoutCancel(t.Context()), session, block) })
	for deadline := time.Now().Add(callTimeout); ; time.Sleep(20 * time.Millisecond) {
		var raw json.RawMessage
		if err := ctl.terminalMethod(t.Context(), session, block, "pwd", nil, &raw); err == nil &&
			strings.Contains(string(raw), mark+`"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rex did not read the output; pwd %s", raw)
		}
	}
	return read(t, ctl, session, block)
}

// read is what rex holds of a terminal now.
func read(t *testing.T, ctl *control, session, block string) liveTerminal {
	t.Helper()
	terminal := liveTerminal{block: block}
	var err error
	if terminal.rows, terminal.cols, err = ctl.size(t.Context(), session, block); err != nil {
		t.Fatal(err)
	}
	var formatted struct {
		Content string `json:"content"`
	}
	if err := ctl.terminalMethod(t.Context(), session, block, "format", map[string]any{"format": "vt", "extra_cursor": true}, &formatted); err != nil {
		t.Fatal(err)
	}
	terminal.vt = formatted.Content
	var modes json.RawMessage
	if err := ctl.terminalMethod(t.Context(), session, block, "modes", nil, &modes); err != nil {
		t.Fatal(err)
	}
	terminal.modes = string(modes)
	return terminal
}

// snapshotOf decodes the snapshot rex gives a data connection to a block.
func snapshotOf(t *testing.T, ctl *control, session, socket, block string) *ghostsnp.Snapshot {
	t.Helper()
	ticket, err := ctl.dataTicket(t.Context(), session, block)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := DialData(t.Context(), socket, ticket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	snapshot, err := stream.Snapshot(ctx, ghostsnp.Options{MaxHistory: 1000})
	if err != nil {
		t.Fatalf("decode rex's snapshot: %v", err)
	}
	return snapshot
}

func lines(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "line %d\r\n", i)
	}
	return b.String()
}

func TestLiveSnapshotRepaints(t *testing.T) {
	ctl, session, socket := liveRex(t)
	cases := []struct {
		name   string
		output string
		// capped is set where there is more scrollback than a repaint
		// carries, and only its newest is redrawn.
		capped bool
	}{
		{name: "text and styles", output: "plain \x1b[1;31mred bold\x1b[0m \x1b[3;4;7mitalic\x1b[0m\r\n" +
			"\x1b[38;5;200;48;2;1;2;3m256 and rgb\x1b[0m \x1b[4:3;58;5;9mcurly\x1b[0m\r\n\x1b[9;53;2;5mrest"},
		{name: "wide text and graphemes", output: "wide 漢字 é 👨‍👩‍👧 end\r\n" + strings.Repeat("漢", 25) + "\r\ntail"},
		{name: "a wrapped line", output: strings.Repeat("abcdefghij", 11) + "\r\nafter"},
		{name: "a wrap still to come", output: "\x1b[3;1H" + strings.Repeat("x", liveCols)},
		{name: "backgrounds", output: "\x1b[44m\x1b[2J\x1b[Hon blue\r\n\x1b[41m\x1b[K\x1b[0m\r\n\x1b[42mshort\x1b[0m"},
		{name: "scrollback", output: lines(1, 200) + "last"},
		{name: "more scrollback than a page", output: lines(1, 3000) + "\x1b[32mlast\x1b[0m", capped: true},
		{name: "a scrolling region and origin", output: "\x1b[3;9r\x1b[?6h\x1b[2;4Hhere\x1b[3;2H"},
		{name: "left and right margins", output: "\x1b[?69h\x1b[5;20s\x1b[2;8r\x1b[4;9Hboxed"},
		{name: "modes", output: "\x1b[?1h\x1b[?25l\x1b[?1002h\x1b[?1006h\x1b[?2004h\x1b[?1004h\x1b=\x1b[?7l\x1b[4h!"},
		{name: "the alternate screen", output: lines(1, 30) + "\x1b[?1049h\x1b[2J\x1b[Halternate\x1b[5;5H\x1b[36mhere"},
		{name: "character sets", output: "\x1b(0lqqk\x1b(B text \x1b)0\x0eqq"},
		{name: "a hyperlink", output: "\x1b]8;id=a;https://example.test/\x1b\\link\x1b]8;;\x1b\\ plain"},
		{name: "tab stops", output: "\x1b[3g\x1b[1;5H\x1bH\x1b[1;20H\x1bH\r\ta\tb"},
		{name: "a saved cursor", output: "\x1b[4;7H\x1b[35m\x1b7\x1b[0m\x1b[1;1Hmoved"},
		{name: "an erased screen", output: lines(1, 20) + "\x1b[2J\x1b[H"},
		{name: "an open pen", output: "text \x1b[1;33m"},
		{name: "an empty screen", output: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			original := draw(t, ctl, session, []byte(c.output))
			snapshot := snapshotOf(t, ctl, session, socket, original.block)
			replayed := draw(t, ctl, session, snapshot.VT())
			if c.capped {
				original.vt = original.vt[max(len(original.vt)-len(replayed.vt), 0):]
			}
			compare(t, original, replayed)
			// What the program does next lands the same on both: the cursor,
			// the pen, the modes and the margins were restored, not only
			// the text.
			const next = "NEXT\twide 漢\r\nmore\r\n\r\nlast\x1b8saved\x1b[?1049lprimary"
			original = draw(t, ctl, session, []byte(c.output+next))
			replayed = draw(t, ctl, session, append(snapshot.VT(), next...))
			if c.capped {
				original.vt = original.vt[max(len(original.vt)-len(replayed.vt), 0):]
			}
			compare(t, original, replayed)
		})
	}
}

func compare(t *testing.T, original, replayed liveTerminal) {
	t.Helper()
	if original.vt != replayed.vt {
		t.Errorf("the redraw differs\n original %q\n replayed %q", original.vt, replayed.vt)
	}
	if original.modes != replayed.modes {
		t.Errorf("the modes differ\n original %s\n replayed %s", original.modes, replayed.modes)
	}
}

// A sequence the terminal had only part of when the snapshot was taken is
// finished by the output after it.
func TestLiveSnapshotContinuation(t *testing.T) {
	ctl, session, socket := liveRex(t)
	path := filepath.Join(t.TempDir(), "part")
	if err := os.WriteFile(path, []byte("a \x1b[3"), 0o600); err != nil {
		t.Fatal(err)
	}
	block, err := ctl.openTerminal(t.Context(), session, "live",
		[]string{"/bin/sh", "-c", "stty raw -echo; cat " + path + "; exec sleep 600"}, nil, liveRows, liveCols)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctl.closeBlock(context.WithoutCancel(t.Context()), session, block) })
	var snapshot *ghostsnp.Snapshot
	for deadline := time.Now().Add(callTimeout); ; time.Sleep(50 * time.Millisecond) {
		snapshot = snapshotOf(t, ctl, session, socket, block)
		if len(snapshot.Continuation) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rex's snapshot never held the unfinished sequence")
		}
	}
	if string(snapshot.Continuation) != "\x1b[3" {
		t.Errorf("continuation = %q", snapshot.Continuation)
	}
	compare(t,
		draw(t, ctl, session, []byte("a \x1b[31mred")),
		draw(t, ctl, session, append(snapshot.VT(), "1mred"...)))
}
