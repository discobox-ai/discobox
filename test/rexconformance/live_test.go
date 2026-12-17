//go:build linux

package rexconformance

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// rexEnv names the rex binary the live tests run. Unset, they are skipped:
// a bare `rex` on PATH may be (R)?ex, which has the same name.
const rexEnv = "DISCOBOX_TEST_REX"

// rex is not pinned, so these tests fail only when it stops doing something
// Discobox relies on. What it lacks today they log, so that a release which
// fills a gap does not turn every build red.

// server is a rex server run as discobox-rex-user.service runs it: one private
// Unix socket, with restore off unless restore is set.
type server struct {
	binary, dir, socket string
	// restore brings saved sessions back, shell is the login shell, and
	// config the config file, when a test needs them.
	restore       bool
	shell, config string
	cmd           *exec.Cmd
	log           *bytes.Buffer
}

func startServer(t *testing.T, with ...func(*server)) *server {
	t.Helper()
	binary := os.Getenv(rexEnv)
	if binary == "" {
		t.Skipf("set %s to a rex binary to run the live conformance tests", rexEnv)
	}
	// Short: a Unix socket's path has about a hundred bytes.
	dir, err := os.MkdirTemp("", "rex")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &server{binary: binary, dir: dir, socket: filepath.Join(dir, "server.sock"), shell: "/bin/sh"}
	for _, set := range with {
		set(s)
	}
	// Before the start, which a rex that will not run fails: its log is what
	// says why.
	t.Cleanup(func() {
		s.stop(t)
		if t.Failed() {
			t.Logf("rex server log:\n%s", s.log)
		}
	})
	s.start(t)
	return s
}

func (s *server) start(t *testing.T) {
	t.Helper()
	s.log = &bytes.Buffer{}
	// The server outlives the test's context: stop ends it, with SIGTERM.
	s.cmd = exec.CommandContext(context.WithoutCancel(t.Context()), s.binary, "server", "run", //nolint:gosec // The binary under test, which the caller names.
		"--listen", "unix://"+s.socket, "--socket-mode", "0600",
		"--state-dir", filepath.Join(s.dir, "state"), "--restore="+strconv.FormatBool(s.restore), "--log-level", "warn")
	if s.config != "" {
		s.cmd.Args = append(s.cmd.Args, "--config", s.config)
	}
	s.cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + s.dir, "XDG_RUNTIME_DIR=" + s.dir, "SHELL=" + s.shell}
	s.cmd.Dir = s.dir
	s.cmd.Stdout, s.cmd.Stderr = s.log, s.log
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the server's socket", func() bool {
		info, err := os.Stat(s.socket)
		return err == nil && info.Mode()&os.ModeSocket != 0
	})
}

func (s *server) stop(t *testing.T) {
	t.Helper()
	if s.cmd == nil || s.cmd.Process == nil {
		return
	}
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(callTimeout):
		_ = s.cmd.Process.Kill()
		<-done
		t.Error("rex server did not stop on SIGTERM")
	}
	s.cmd = nil
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(callTimeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// session is a session the control connection is attached to, as the sandbox
// agent holds the box's one session.
type session struct {
	*control
	id string
}

func newSession(t *testing.T, c *control, label string) session {
	t.Helper()
	var created struct {
		ID string `json:"session_id"`
	}
	c.call(t, "session.create", map[string]any{"label": label}, &created)
	c.call(t, "session.attach", map[string]any{"session_id": created.ID}, nil)
	return session{control: c, id: created.ID}
}

// terminal opens a window holding one terminal block with the given options.
func (s session) terminal(t *testing.T, options map[string]any) string {
	t.Helper()
	var created struct {
		Blocks []string `json:"block_ids"`
	}
	s.call(t, "session.new_window", map[string]any{
		"session_id": s.id,
		"layout":     map[string]any{"block": map[string]any{"flavor": shellFlavor, "options": options}},
	}, &created)
	if len(created.Blocks) != 1 {
		t.Fatalf("new window made blocks %v", created.Blocks)
	}
	return created.Blocks[0]
}

// script runs a shell script directly as a block's program, which stays
// open once it exits, as the launcher's block does (ADR 26-12-08-817 §4).
func (s session) script(t *testing.T, script string) string {
	t.Helper()
	return s.terminal(t, map[string]any{
		"shell":   "none",
		"command": []string{"/bin/sh", "-c", script},
		"exit":    map[string]any{"on_completion": false},
	})
}

func (s session) method(t *testing.T, block, name string, args, result any) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	s.call(t, terminalCreator+"."+name, map[string]any{"session_id": s.id, "block_id": block, "args": args}, result)
}

func (s session) screen(t *testing.T, block, format string) string {
	t.Helper()
	var result struct {
		Content string `json:"content"`
	}
	s.method(t, block, "format", map[string]any{"format": format}, &result)
	return result.Content
}

func (s session) shows(t *testing.T, block, text string) {
	t.Helper()
	eventually(t, fmt.Sprintf("%q on the screen", text), func() bool {
		return strings.Contains(s.screen(t, block, "text"), text)
	})
}

func readFile(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func TestLiveServer(t *testing.T) {
	s := startServer(t)
	c := openControl(t, s.socket)

	var version struct {
		Version  string `json:"rex_version"`
		Revision int    `json:"api_revision"`
	}
	c.call(t, "server.version", nil, &version)
	t.Logf("rex %s, API revision %d", version.Version, version.Revision)

	info, err := os.Stat(s.socket)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("socket mode = %o, want 600", info.Mode().Perm())
	}
}

// Restore off: a restarted server has none of what the one before it had.
func TestLiveRestoreOff(t *testing.T) {
	s := startServer(t)
	first := newSession(t, openControl(t, s.socket), "box")
	first.script(t, "sleep 600")
	s.stop(t)
	s.start(t)
	var list struct {
		Sessions []any `json:"sessions"`
	}
	openControl(t, s.socket).call(t, "session.list", nil, &list)
	if len(list.Sessions) != 0 {
		t.Fatalf("a restarted server kept sessions %v", list.Sessions)
	}
}

// What the launcher relies on of a block's program: it is the server's child,
// its environment can be set, and its exit is reported while the block stays.
func TestLiveBlockProgram(t *testing.T) {
	s := startServer(t)
	box := newSession(t, openControl(t, s.socket), "box")

	report := filepath.Join(s.dir, "report")
	block := box.terminal(t, map[string]any{
		"shell":   "none",
		"command": []string{"/bin/sh", "-c", `echo "$PPID $DISCOBOX_PROBE" > ` + report + `; exit 7`},
		"env":     map[string]any{"DISCOBOX_PROBE": "set"},
		"exit":    map[string]any{"on_completion": false},
	})
	exited := box.await(t, "child_exited", func(e event) bool { return e.BlockID == block && e.Name == "child_exited" })
	var status struct {
		ExitCode *int `json:"exit_code"`
	}
	decode(t, exited.Payload, &status)
	if status.ExitCode == nil || *status.ExitCode != 7 {
		t.Errorf("child_exited = %s, want exit_code 7", exited.Payload)
	}
	if got, want := strings.TrimSpace(readFile(report)), fmt.Sprintf("%d set", s.cmd.Process.Pid); got != want {
		t.Errorf("program saw parent and env %q, want %q", got, want)
	}
	var view json.RawMessage
	box.call(t, "session.list_blocks", map[string]any{"session_id": box.id}, &view)
	if !bytes.Contains(view, []byte(block)) {
		t.Errorf("block closed when its program exited: %s", view)
	}

	killed := box.script(t, "kill -TERM $$")
	exited = box.await(t, "child_exited", func(e event) bool { return e.BlockID == killed && e.Name == "child_exited" })
	t.Logf("child_exited for a program killed by SIGTERM: %s", exited.Payload)
}

// Whether block.close ends a descendant in a session of its own. While it
// does not, an exec's scope is what cleans its process tree up.
func TestLiveBlockCloseAndADetachedChild(t *testing.T) {
	s := startServer(t)
	box := newSession(t, openControl(t, s.socket), "box")
	pids := filepath.Join(s.dir, "pids")
	block := box.script(t, `setsid sleep 600 </dev/null >/dev/null 2>&1 & echo "$$ $!" > `+pids+`; wait`)
	eventually(t, "the program's pids", func() bool { return len(strings.Fields(readFile(pids))) == 2 })
	program, detached := atoi(t, strings.Fields(readFile(pids))[0]), atoi(t, strings.Fields(readFile(pids))[1])
	t.Cleanup(func() { _ = syscall.Kill(detached, syscall.SIGKILL) })
	// setsid(1) has to have left the program's session before the close.
	eventually(t, "the detached child's own session", func() bool { return strings.TrimSpace(readFile(fmt.Sprintf("/proc/%d/comm", detached))) == "sleep" })

	box.call(t, "block.close", map[string]any{"session_id": box.id, "block_id": block}, nil)
	eventually(t, "the program to end", func() bool { return !alive(program) })
	t.Logf("detached child survives block.close: %t", alive(detached))
}

// A block's program can be adopted into a transient scope before it starts
// anything, and stopping the scope ends every descendant. Needs root on a
// systemd host, as the sandbox agent has.
func TestLiveScopeAdoption(t *testing.T) {
	s := startServer(t)
	if os.Geteuid() != 0 {
		t.Skip("adopting a process into a scope needs root")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("systemd is not running")
	}
	box := newSession(t, openControl(t, s.socket), "box")
	pidFile, gate, pids := filepath.Join(s.dir, "pid"), filepath.Join(s.dir, "go"), filepath.Join(s.dir, "pids")
	block := box.script(t, `echo $$ > `+pidFile+`
while [ ! -e `+gate+` ]; do sleep 0.05; done
setsid sleep 600 </dev/null >/dev/null 2>&1 &
detached=$!
sleep 600 &
echo "$detached $!" > `+pids+`
wait`)
	eventually(t, "the program's pid", func() bool { return strings.TrimSpace(readFile(pidFile)) != "" })
	program := atoi(t, strings.TrimSpace(readFile(pidFile)))

	scope := fmt.Sprintf("discobox-rexconformance-%d.scope", program)
	systemctl := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil { //nolint:gosec // This test's own commands.
			t.Fatalf("%v: %v: %s", args, err, out)
		}
	}
	systemctl("busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))", scope, "fail",
		"3", "PIDs", "au", "1", strconv.Itoa(program), "KillMode", "s", "control-group", "OOMPolicy", "s", "continue", "0")
	t.Cleanup(func() { _ = exec.CommandContext(context.WithoutCancel(t.Context()), "systemctl", "stop", scope).Run() })
	eventually(t, "the program in its scope", func() bool {
		return strings.Contains(readFile(fmt.Sprintf("/proc/%d/cgroup", program)), scope)
	})

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the descendants' pids", func() bool { return len(strings.Fields(readFile(pids))) == 2 })
	descendants := []int{program}
	for _, field := range strings.Fields(readFile(pids)) {
		descendants = append(descendants, atoi(t, field))
	}
	for _, pid := range descendants {
		if cgroup := readFile(fmt.Sprintf("/proc/%d/cgroup", pid)); !strings.Contains(cgroup, scope) {
			t.Errorf("pid %d is outside the scope: %s", pid, cgroup)
		}
	}

	systemctl("systemctl", "stop", scope)
	for _, pid := range descendants {
		eventually(t, fmt.Sprintf("pid %d to end", pid), func() bool { return !alive(pid) })
	}
	box.await(t, "child_exited", func(e event) bool { return e.BlockID == block && e.Name == "child_exited" })
}

func alive(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return false
	}
	// A zombie nothing has reaped yet has ended.
	stat := readFile(fmt.Sprintf("/proc/%d/stat", pid))
	i := strings.LastIndexByte(stat, ')')
	return i < 0 || !strings.HasPrefix(stat[i+1:], " Z")
}

func atoi(t *testing.T, value string) int {
	t.Helper()
	n, err := strconv.Atoi(value)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

type namedKey struct {
	name      string
	key, mods string
	codepoint rune
	text      string
	want      string
	appCursor string
}

// sendKey sends a key press as block.event takes it.
func (s session) sendKey(t *testing.T, block string, key namedKey) {
	t.Helper()
	s.call(t, "block.event", map[string]any{
		"session_id": s.id, "block_id": block,
		"event": map[string]any{"type": "key", "payload": map[string]any{
			"key": key.key, "mods": key.mods, "consumed_mods": "", "text": key.text,
			"unshifted_codepoint": key.codepoint, "composing": false, "action": "press",
		}},
	}, nil)
}

// namedKeys is every named key POST .../input takes, with the bytes it writes
// today (sandbox-agent/shimruntime/text.go), as a key event.
func namedKeys() []namedKey {
	keys := []namedKey{
		{name: "Enter", key: "enter", want: "\r"},
		{name: "Space", key: "space", codepoint: ' ', text: " ", want: " "},
		{name: "Tab", key: "tab", want: "\t"},
		{name: "Escape", key: "escape", want: "\x1b"},
		{name: "Backspace", key: "backspace", want: "\x7f"},
		{name: "Delete", key: "delete", want: "\x1b[3~"},
		{name: "Up", key: "arrow_up", want: "\x1b[A", appCursor: "\x1bOA"},
		{name: "Down", key: "arrow_down", want: "\x1b[B", appCursor: "\x1bOB"},
		{name: "Right", key: "arrow_right", want: "\x1b[C", appCursor: "\x1bOC"},
		{name: "Left", key: "arrow_left", want: "\x1b[D", appCursor: "\x1bOD"},
		{name: "Home", key: "home", want: "\x1b[H", appCursor: "\x1bOH"},
		{name: "End", key: "end", want: "\x1b[F", appCursor: "\x1bOF"},
		{name: "PageUp", key: "page_up", want: "\x1b[5~"},
		{name: "PageDown", key: "page_down", want: "\x1b[6~"},
	}
	for letter := 'a'; letter <= 'z'; letter++ {
		key := namedKey{name: "C-" + string(letter), key: "key_" + string(letter), mods: "ctrl", codepoint: letter, want: string(letter - 'a' + 1)}
		// A terminal sends Ctrl+I and Ctrl+M as Tab and Enter, which is how
		// they have to be sent (TestLiveAmbiguousControlKeys).
		switch letter {
		case 'i':
			key.key, key.mods, key.codepoint = "tab", "", 0
		case 'm':
			key.key, key.mods, key.codepoint = "enter", "", 0
		}
		keys = append(keys, key)
	}
	return keys
}

// reader is a raw-mode program that saves what it receives.
func (s session) reader(t *testing.T, enable, path string) string {
	t.Helper()
	block := s.script(t, `stty raw -echo; printf '`+enable+`ready'; exec cat > `+path)
	s.shows(t, block, "ready")
	return block
}

func TestLiveNamedKeys(t *testing.T) {
	s := startServer(t)
	box := newSession(t, openControl(t, s.socket), "box")
	for _, mode := range []struct {
		name, enable string
		appCursor    bool
	}{{name: "normal"}, {name: "application cursor", enable: `\033[?1h`, appCursor: true}} {
		t.Run(mode.name, func(t *testing.T) {
			got := filepath.Join(s.dir, strings.ReplaceAll(mode.name, " ", "-"))
			block := box.reader(t, mode.enable, got)
			var want strings.Builder
			for _, key := range namedKeys() {
				before := want.Len()
				if mode.appCursor && key.appCursor != "" {
					want.WriteString(key.appCursor)
				} else {
					want.WriteString(key.want)
				}
				box.sendKey(t, block, key)
				deadline := time.Now().Add(callTimeout)
				for len(readFile(got)) < want.Len() && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if received := readFile(got); received != want.String() {
					t.Fatalf("%s: program received %q, want %q", key.name, received[min(before, len(received)):], want.String()[before:])
				}
			}
		})
	}
}

// A gap against today's input route: Ctrl+I and Ctrl+M sent as key events
// reach the program as nothing, as of rex 1.0.1.
func TestLiveAmbiguousControlKeys(t *testing.T) {
	s := startServer(t)
	box := newSession(t, openControl(t, s.socket), "box")
	got := filepath.Join(s.dir, "input")
	block := box.reader(t, "", got)
	box.sendKey(t, block, namedKey{key: "key_i", mods: "ctrl", codepoint: 'i'})
	box.sendKey(t, block, namedKey{key: "key_m", mods: "ctrl", codepoint: 'm'})
	box.sendKey(t, block, namedKey{key: "key_a", mods: "ctrl", codepoint: 'a'})
	eventually(t, "the input", func() bool { return strings.HasSuffix(readFile(got), "\x01") })
	t.Logf("program received %q for Ctrl+I, Ctrl+M, Ctrl+A", readFile(got))
}

// Text sent as a paste event is bracketed when the program asked for that,
// and terminal.write never is, as POST .../input's text needs.
func TestLivePasteAndWrite(t *testing.T) {
	s := startServer(t)
	box := newSession(t, openControl(t, s.socket), "box")
	got := filepath.Join(s.dir, "input")
	block := box.reader(t, `\033[?2004h`, got)
	box.call(t, "block.event", map[string]any{
		"session_id": box.id, "block_id": block,
		"event": map[string]any{"type": "paste", "payload": map[string]any{"text": "pasted"}},
	}, nil)
	box.method(t, block, "write", map[string]any{"data": "typed"}, nil)
	want := "\x1b[200~pasted\x1b[201~typed"
	eventually(t, "the input", func() bool { return len(readFile(got)) >= len(want) })
	if readFile(got) != want {
		t.Errorf("program received %q, want %q", readFile(got), want)
	}
}

// The reads ScreenText, wait, status and resize are built from
// (ADR 26-12-08-817 §5).
func TestLiveTerminalMethods(t *testing.T) {
	s := startServer(t)
	box := newSession(t, openControl(t, s.socket), "box")
	block := box.script(t, `printf '\033[?1049h\033]2;probe title\033\\'
printf '\033]7501;state=working\033\\'
printf '\033[1mbold\033[0m ready'
exec sleep 600`)
	box.shows(t, block, "bold ready")

	if vt := box.screen(t, block, "vt"); !strings.Contains(vt, "\x1b[") || !strings.Contains(vt, "bold") {
		t.Errorf("vt format = %q", vt)
	}
	var title struct {
		Title string `json:"title"`
	}
	box.method(t, block, "title", nil, &title)
	if title.Title != "probe title" {
		t.Errorf("title = %q", title.Title)
	}
	var modes struct {
		Screen string `json:"screen"`
		Modes  []struct {
			Number int  `json:"number"`
			Set    bool `json:"set"`
		} `json:"modes"`
	}
	box.method(t, block, "modes", nil, &modes)
	altScreen := false
	for _, mode := range modes.Modes {
		altScreen = altScreen || (mode.Number == 1049 && mode.Set)
	}
	if !altScreen || modes.Screen != "alternate" {
		t.Errorf("modes do not report the alternate screen: %q %+v", modes.Screen, modes.Modes)
	}

	box.await(t, "program_status_changed", func(e event) bool { return e.BlockID == block && e.Name == "program_status_changed" })
	var status json.RawMessage
	box.method(t, block, "program_status", nil, &status)
	if !bytes.Contains(status, []byte(`"working"`)) {
		t.Errorf("program_status = %s", status)
	}

	box.call(t, "session.own_block", map[string]any{"session_id": box.id, "block_ids": []string{block}}, nil)
	box.method(t, block, "resize", map[string]any{"columns": 101, "rows": 33}, nil)
	eventually(t, "the new size", func() bool {
		var size struct {
			Columns int `json:"columns"`
			Rows    int `json:"rows"`
		}
		box.method(t, block, "size", nil, &size)
		return size.Columns == 101 && size.Rows == 33
	})
}

// The data stream: HELLO is answered by a WELCOME, then a binary Ghostty
// snapshot, then the program's output as it writes it. No VT snapshot is
// offered, which is what the attach bridge still lacks (ADR 26-12-08-817 §7).
func TestLiveDataStream(t *testing.T) {
	s := startServer(t)
	box := newSession(t, openControl(t, s.socket), "box")
	gate := filepath.Join(s.dir, "go")
	block := box.script(t, `printf 'before-attach'
while [ ! -e `+gate+` ]; do sleep 0.05; done
printf 'after-attach'
exec sleep 600`)
	box.shows(t, block, "before-attach")

	data, welcome := box.openData(t, box.id, block)
	if len(welcome) != 32 || welcome[0] != 0x81 {
		t.Fatalf("WELCOME = %x, want 32 bytes starting 81", welcome)
	}
	nonce := binary.LittleEndian.Uint64(welcome[24:])
	snapshot := readData(t, data)
	if !bytes.HasPrefix(snapshot, []byte("GHOSTSNP")) {
		t.Fatalf("first message starts %q, want a GHOSTSNP snapshot", snapshot[:min(16, len(snapshot))])
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var stream []byte
	for !bytes.Contains(stream, []byte("after-attach")) {
		next := readData(t, data)
		if bytes.HasPrefix(next, []byte("\x1b_rex")) && !bytes.HasPrefix(next, fmt.Appendf(nil, "\x1b_rex1;%d;", nonce)) {
			t.Errorf("in-band message %q does not carry the WELCOME's nonce %d", next, nonce)
		}
		stream = append(stream, next...)
	}
	if bytes.Contains(stream, []byte("before-attach")) {
		t.Errorf("output after the snapshot repeats what the snapshot holds: %q", stream)
	}
}

// The block flavors there are. None runs a process on pipes, as of rex 1.0.1,
// so services, one-shots and sftp stay on exec-shim (ADR 26-12-08-817 §6).
func TestLiveBlockFlavors(t *testing.T) {
	s := startServer(t)
	var list struct {
		Creators []struct {
			Flavors []struct {
				Flavor string `json:"flavor"`
			} `json:"flavors"`
		} `json:"creators"`
	}
	openControl(t, s.socket).call(t, "block_creator.list", nil, &list)
	var flavors []string
	for _, creator := range list.Creators {
		for _, flavor := range creator.Flavors {
			flavors = append(flavors, flavor.Flavor)
		}
	}
	slices.Sort(flavors)
	t.Logf("block flavors: %v", flavors)
	if !slices.Contains(flavors, shellFlavor) {
		t.Errorf("no %s flavor", shellFlavor)
	}
}
