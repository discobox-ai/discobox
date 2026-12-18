//go:build linux

package rexproject

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

// rexEnv names the rex binary the live tests run, as test/rexconformance's
// do. Unset, they are skipped.
const rexEnv = "DISCOBOX_TEST_REX"

// liveBox is a rex server standing in for a box: what the box's Rex route
// carries a client onto, reached here straight on its socket.
type liveBox struct {
	Box
	socket string
	// stop ends the box's rex, as a box that stops ends it.
	stop func()
}

// liveBoxes are a project's boxes, each its own rex server.
type liveBoxes struct {
	project string
	boxes   []liveBox

	mu sync.Mutex
	// dials are the dials made, each "<sandbox> <path> start|running".
	dials []string
}

func (b *liveBoxes) dialed() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.dials...)
}

func (b *liveBoxes) List(_ context.Context, projectID string) ([]Box, error) {
	if projectID != b.project {
		return nil, nil
	}
	var boxes []Box
	for _, box := range b.boxes {
		boxes = append(boxes, box.Box)
	}
	return boxes, nil
}

func (b *liveBoxes) Dial(ctx context.Context, projectID, sandboxID, path string, protocols []string, start bool) (*websocket.Conn, func(), error) {
	how := "running"
	if start {
		how = "start"
	}
	b.mu.Lock()
	b.dials = append(b.dials, sandboxID+" "+path+" "+how)
	b.mu.Unlock()
	for _, box := range b.boxes {
		if projectID != b.project || box.ID != sandboxID {
			continue
		}
		socket := box.socket
		conn, response, err := websocket.Dial(ctx, "ws://rex"+strings.TrimPrefix(path, "/api/rex"), &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			}}},
			Subprotocols: protocols,
		})
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if err != nil {
			return nil, nil, err
		}
		return conn, func() {}, nil
	}
	return nil, nil, fmt.Errorf("no box %s in project %s", sandboxID, projectID)
}

// startRex runs a rex server as a box runs it, with one session as a box's
// agent makes it, and returns its socket and what stops it.
func startRex(t *testing.T, binary, label string) (string, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "rex")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "server.sock")
	log := &bytes.Buffer{}
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), binary, "server", "run", //nolint:gosec // The binary under test.
		"--listen", "unix://"+socket, "--state-dir", filepath.Join(dir, "state"), "--restore=false", "--log-level", "warn")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_RUNTIME_DIR=" + dir, "SHELL=/bin/sh"}
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
	})
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			t.Logf("rex %s log:\n%s", label, log)
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rex %s did not listen:\n%s", label, log)
		}
		time.Sleep(50 * time.Millisecond)
	}
	runRex(t, binary, dir, "unix://"+socket, "new", label)
	return socket, stop
}

// runRex runs the official rex CLI against a server.
func runRex(t *testing.T, binary, home, server string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, append([]string{"--autostart=false", "-S", server}, args...)...) //nolint:gosec // The binary under test.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_RUNTIME_DIR=" + home, "SHELL=/bin/sh", "TERM=xterm"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("rex %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// liveEndpoint serves a project of two boxes, each a rex server, at an
// address the rex CLI takes, as the caller user. A request for another
// project is made by another user, who is in that project alone.
type liveEndpoint struct {
	url, binary, home string
	boxes             *liveBoxes
}

func startEndpoint(t *testing.T) *liveEndpoint {
	t.Helper()
	binary := os.Getenv(rexEnv)
	if binary == "" {
		t.Skipf("set %s to a rex binary to run the live Rex endpoint tests", rexEnv)
	}
	boxes := &liveBoxes{project: "proj_a"}
	for _, box := range []Box{{ID: "sbx_one", Label: "one"}, {ID: "sbx_two", Label: "two"}} {
		socket, stop := startRex(t, binary, box.Label)
		boxes.boxes = append(boxes.boxes, liveBox{Box: box, socket: socket, stop: stop})
	}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := r.Header.Get("X-Test-User")
			if user == "" {
				user = "usr_a"
			}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: user})))
		})
	})
	New(t.Context(), boxes, newMembers("proj_a", "usr_a", "usr_b")).RegisterRoutes(router)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	home := t.TempDir()
	return &liveEndpoint{url: server.URL + "/api/rex/proj_a", binary: binary, home: home, boxes: boxes}
}

func (e *liveEndpoint) rex(t *testing.T, args ...string) string {
	t.Helper()
	return runRex(t, e.binary, e.home, e.url, args...)
}

// TestTheRexCLIReachesEveryBoxOfAProject runs the official rex CLI against
// the project endpoint: it lists both boxes as sessions, and types into and
// reads each one's terminal, routed to its own box.
func TestTheRexCLIReachesEveryBoxOfAProject(t *testing.T) {
	e := startEndpoint(t)
	listed := e.rex(t, "ls")
	for _, label := range []string{"one", "two"} {
		if !strings.Contains(listed, label) {
			t.Fatalf("rex ls does not list %s:\n%s", label, listed)
		}
	}
	for _, label := range []string{"one", "two"} {
		e.rex(t, "send", "-s", label, "echo hello-from-"+label)
		e.rex(t, "send-key", "-s", label, "enter")
	}
	for _, label := range []string{"one", "two"} {
		want := "hello-from-" + label
		deadline := time.Now().Add(10 * time.Second)
		for {
			screen := e.rex(t, "capture", "-s", label)
			// The command typed, and its output on a line of its own.
			if strings.Count(screen, want) >= 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s's screen never showed %q:\n%s", label, want, screen)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	other := "hello-from-two"
	if screen := e.rex(t, "capture", "-s", "one"); strings.Contains(screen, other) {
		t.Fatalf("box one's screen shows what was typed into box two:\n%s", screen)
	}
}

// openData opens a data connection with a handshake message, and returns
// what the endpoint answered it with.
func openData(t *testing.T, e *liveEndpoint, user string, handshake []byte) (*websocket.Conn, []byte) {
	t.Helper()
	url := "ws" + strings.TrimPrefix(e.url, "http") + "/api/data"
	conn, response, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{
		Subprotocols: []string{rexrelay.TerminalDataProtocol}, HTTPHeader: http.Header{"X-Test-User": {user}},
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(-1)
	t.Cleanup(func() { _ = conn.CloseNow() })
	if err := conn.Write(t.Context(), websocket.MessageBinary, handshake); err != nil {
		t.Fatal(err)
	}
	_, answer, err := conn.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return conn, answer
}

func ticketHello(t *testing.T, ticket string) []byte {
	t.Helper()
	id, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte{dataHello}, id...)
}

// TestABootstrappedClientReachesBothBoxesData bootstraps a client onto both
// boxes with terminal tickets, opens each terminal's data stream, resumes
// one after its connection drops, and continues the client after its
// control connection drops: the terminals' output is there again, and
// nothing restarted.
func TestABootstrappedClientReachesBothBoxesData(t *testing.T) {
	e := startEndpoint(t)
	c, welcome := dialControl(t, e.url, "usr_a", "", "")
	listed := payloadOf(t, c.call("session.list", nil))
	sessions, _ := listed["sessions"].([]any)
	if len(sessions) != 2 {
		t.Fatalf("sessions = %v", listed)
	}
	var ids []string
	for _, s := range sessions {
		ids = append(ids, s.(map[string]any)["session_id"].(string))
	}
	booted := payloadOf(t, c.call("session.bootstrap", map[string]any{
		"event_scope": "all", "attach_session_ids": ids,
		"data_tickets": []any{map[string]any{"creator_name": "com.superlogical.terminal", "data_ref_id": "terminal", "subprotocol": rexrelay.TerminalDataProtocol}},
	}))
	attached, _ := booted["attached_sessions"].([]any)
	tickets, _ := booted["data_tickets"].([]any)
	if len(attached) != 2 || len(tickets) != 2 {
		t.Fatalf("bootstrap attached %d sessions with %d tickets: %v", len(attached), len(tickets), booted)
	}
	for i, a := range attached {
		session := a.(map[string]any)["session"].(map[string]any)
		if session["session_id"] != ids[i] {
			t.Fatalf("attached session %d is %v, want %s", i, session["session_id"], ids[i])
		}
		view := a.(map[string]any)["view"].(map[string]any)
		if view["session_id"] != ids[i] || view["label"] != []string{"one", "two"}[i] {
			t.Fatalf("view %d names %v %v", i, view["session_id"], view["label"])
		}
	}
	// Each ticket opens its own box's terminal.
	var streams []*websocket.Conn
	var welcomes [][]byte
	for _, ticket := range tickets {
		conn, answer := openData(t, e, "usr_a", ticketHello(t, ticket.(map[string]any)["ticket"].(string)))
		if len(answer) != welcomeSize || answer[0] != dataWelcome {
			t.Fatalf("data handshake answered %x", answer)
		}
		streams = append(streams, conn)
		welcomes = append(welcomes, answer)
	}
	// Typing into box one shows on box one's stream.
	block := tickets[0].(map[string]any)["block_id"].(string)
	session := tickets[0].(map[string]any)["session_id"].(string)
	if session != ids[0] {
		t.Fatalf("ticket names session %s, want %s", session, ids[0])
	}
	// The stream starts with a snapshot, which a size message follows. Output
	// from here on arrives as the program wrote it.
	snapshot := readUntilOutput(t, streams[0], `"type":"resize"`)
	// The resume must count every byte the box sent, or the box refuses it,
	// so the terminal writes nothing after the marker's line: cat writes
	// only what is typed next, and the shell's prompt never comes.
	payloadOf(t, c.call("com.superlogical.terminal.write", map[string]any{"session_id": session, "block_id": block, "args": map[string]any{"data": "echo stream-marker; exec cat\n"}}))
	received := snapshot + readUntilOutput(t, streams[0], "stream-marker\r\n")

	// The stream resumes on a new connection, from the byte after the last
	// one read, with the endpoint's token.
	_ = streams[0].CloseNow()
	resume := append(append([]byte{dataResume}, welcomes[0][1:17]...), binary.LittleEndian.AppendUint64(nil, uint64(received))...)
	resumed, answer := openData(t, e, "usr_a", resume)
	if len(answer) != welcomeSize || answer[0] != dataWelcome {
		t.Fatalf("resume answered %x", answer)
	}
	payloadOf(t, c.call("com.superlogical.terminal.write", map[string]any{"session_id": session, "block_id": block, "args": map[string]any{"data": "echo after-resume\n"}}))
	readUntil(t, resumed, "after-resume")

	// The control connection drops; the client continues on a new one.
	token := welcome["client"].(map[string]any)["reconnect_token"].(string)
	_ = c.conn.CloseNow()
	again, rewelcome := dialControl(t, e.url, "usr_a", "", token)
	if rewelcome["client"].(map[string]any)["resumed"] != true || rewelcome["client"].(map[string]any)["id"] != welcome["client"].(map[string]any)["id"] {
		t.Fatalf("reconnect did not continue the client: %v", rewelcome)
	}
	payloadOf(t, again.call("com.superlogical.terminal.write", map[string]any{"session_id": session, "block_id": block, "args": map[string]any{"data": "echo after-reconnect\n"}}))
	readUntil(t, resumed, "after-reconnect")
	screen := payloadOf(t, again.call("com.superlogical.terminal.format", map[string]any{"session_id": session, "block_id": block}))
	if content, _ := screen["content"].(string); !strings.Contains(content, "stream-marker") {
		t.Fatalf("box one's screen lost what was typed before the reconnect:\n%v", screen)
	}
}

// readUntilOutput reads a data stream until it holds output, and returns how
// many stream bytes it read, including any that came after output in the same
// message. It is a resume's count only if the terminal writes nothing after
// output; the caller makes sure of that.
func readUntilOutput(t *testing.T, conn *websocket.Conn, output string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var got bytes.Buffer
	for !strings.Contains(got.String(), output) {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read for %q: %v; read %q", output, err, got.Bytes())
		}
		got.Write(data)
	}
	return got.Len()
}

// readUntil reads a data stream until it holds marker twice, the command
// typed and its output. The terminal may write more after the marker, a
// shell's prompt for one, so what it read is no resume's count.
func readUntil(t *testing.T, conn *websocket.Conn, marker string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var got bytes.Buffer
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read for %q: %v; read %q", marker, err, got.Bytes())
		}
		got.Write(data)
		if strings.Count(got.String(), marker) >= 2 {
			return
		}
	}
}

// TestAnotherCallerIsRefusedTheProjectsData shows a ticket and a stream
// token work only for the caller they were handed to.
func TestAnotherCallerIsRefusedTheProjectsData(t *testing.T) {
	e := startEndpoint(t)
	c, _ := dialControl(t, e.url, "usr_a", "", "")
	sessions := payloadOf(t, c.call("session.list", nil))["sessions"].([]any)
	session := sessions[0].(map[string]any)["session_id"].(string)
	view := payloadOf(t, c.call("session.attach", map[string]any{"session_id": session}))["view"].(map[string]any)
	window := view["windows"].([]any)[0].(map[string]any)
	block := window["focused_block_id"].(string)
	connect := func() string {
		ticket := payloadOf(t, c.call("data.connect", map[string]any{"session_id": session, "block_id": block, "data_ref_id": "terminal", "subprotocol": rexrelay.TerminalDataProtocol}))
		return ticket["ticket"].(string)
	}
	_, answer := openData(t, e, "usr_b", ticketHello(t, connect()))
	if !bytes.Equal(answer, []byte{dataReject, rejectUnknown}) {
		t.Fatalf("another user's data connection was answered %x", answer)
	}
	// The owner's ticket works, and its stream's token is the owner's too.
	_, welcome := openData(t, e, "usr_a", ticketHello(t, connect()))
	if len(welcome) != welcomeSize || welcome[0] != dataWelcome {
		t.Fatalf("data handshake answered %x", welcome)
	}
	resume := append(append([]byte{dataResume}, welcome[1:17]...), make([]byte, 8)...)
	if _, answer := openData(t, e, "usr_b", resume); !bytes.Equal(answer, []byte{dataReject, rejectUnknown}) {
		t.Fatalf("another user's resume was answered %x", answer)
	}
}

// TestTheEndpointRefusesWhatABoxsSessionIsNot shows the project methods the
// endpoint answers itself, and refuses.
func TestTheEndpointRefusesWhatABoxsSessionIsNot(t *testing.T) {
	e := startEndpoint(t)
	c, _ := dialControl(t, e.url, "usr_a", "", "")
	for _, method := range []string{"session.create", "server.stop", "hosts.put", "client.set_script"} {
		response := c.call(method, map[string]any{})
		failed, _ := response["error"].(map[string]any)
		if failed["code"] != "not_supported" {
			t.Errorf("%s answered %v", method, response)
		}
	}
	response := c.call("session.view", map[string]any{"session_id": "session:not-in-the-project"})
	if failed, _ := response["error"].(map[string]any); failed["code"] != "session_not_found" {
		t.Errorf("a session of no box answered %v", response)
	}
}

// TestAClientsBoxThatGoesAwayIsNotStartedAgain drops a box's rex under a
// client attached to it: the endpoint tries to reach it again, but only as
// it runs, never starting a box that stopped; and the events of both boxes
// reach the client as one stream, in order.
func TestAClientsBoxThatGoesAwayIsNotStartedAgain(t *testing.T) {
	e := startEndpoint(t)
	c, _ := dialControl(t, e.url, "usr_a", "", "")
	sessions := payloadOf(t, c.call("session.list", nil))["sessions"].([]any)
	var ids []string
	for _, s := range sessions {
		ids = append(ids, s.(map[string]any)["session_id"].(string))
	}
	payloadOf(t, c.call("session.attach_all", map[string]any{"event_scope": "all"}))
	for _, id := range ids {
		view := payloadOf(t, c.call("session.attach", map[string]any{"session_id": id}))["view"].(map[string]any)
		block := view["windows"].([]any)[0].(map[string]any)["focused_block_id"].(string)
		payloadOf(t, c.call("com.superlogical.terminal.write", map[string]any{"session_id": id, "block_id": block, "args": map[string]any{"data": "echo hi\r"}}))
	}
	// Events of both boxes, as one stream with the endpoint's seq.
	deadline := time.Now().Add(10 * time.Second)
	for {
		seen := map[string]bool{}
		var last float64
		for _, ev := range c.events {
			seq := ev["seq"].(float64)
			if seq <= last {
				t.Fatalf("event seq %v after %v", seq, last)
			}
			last = seq
			if session := rexLookup(ev, "payload", "payload", "session_id"); session != "" {
				seen[session] = true
			}
		}
		if seen[ids[0]] && seen[ids[1]] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events seen of %v, want both of %v", seen, ids)
		}
		c.call("server.version", nil)
	}
	for _, dial := range e.boxes.dialed() {
		if !strings.HasSuffix(dial, " start") {
			t.Fatalf("a client's own request dialed %q", dial)
		}
	}
	before := len(e.boxes.dialed())
	e.boxes.boxes[0].stop()
	deadline = time.Now().Add(15 * time.Second)
	for len(e.boxes.dialed()) == before {
		if time.Now().After(deadline) {
			t.Fatal("the endpoint never tried to reach the box again")
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, dial := range e.boxes.dialed()[before:] {
		if dial != "sbx_one /rex/api/control running" {
			t.Fatalf("the endpoint reached a box that went away with %q", dial)
		}
	}
}

func rexLookup(value any, path ...string) string {
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			return ""
		}
		value = object[key]
	}
	s, _ := value.(string)
	return s
}
