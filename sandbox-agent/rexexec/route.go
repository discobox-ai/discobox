package rexexec

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/rexrelay"
)

// The box's Rex route (ADR 26-12-08-817 §9): a Rex client's control and data
// connections, carried onto rex's socket. The sandbox agent serves it behind
// its attach scopes, and the pool agent and the server proxy it as they do
// attach. A data connection is passed through as it is. A control connection
// is read: what it types into a terminal is recorded as the exec's input
// (§4), a block it closes is recorded as a stop requested of the exec (ADR
// 26-12-21-903 §4), and what the route refuses never reaches rex (§3).

// ServeControl carries caller's Rex client's control connection onto the
// box's rex-server.
func (r *Runtime) ServeControl(w http.ResponseWriter, req *http.Request, caller execcaller.Caller) {
	if !r.serving(req.Context()) {
		http.Error(w, "Rex is not running in this discobox", http.StatusServiceUnavailable)
		return
	}
	ctx := req.Context()
	upstream, err := dialWebSocket(ctx, r.cfg.Socket, 0, "/api/control", rexrelay.ControlProtocol)
	if err != nil {
		slog.Warn("open a Rex control connection for a client", "error", err)
		http.Error(w, "Rex is not answering in this discobox", http.StatusBadGateway)
		return
	}
	defer func() { _ = upstream.CloseNow() }()
	upstream.SetReadLimit(rexrelay.MaxControlMessage)
	client := rexrelay.Accept(w, req, []string{rexrelay.ControlProtocol}, rexrelay.MaxControlMessage)
	if client == nil {
		return
	}
	defer func() { _ = client.CloseNow() }()
	if client.Subprotocol() != rexrelay.ControlProtocol {
		_ = client.Close(websocket.StatusProtocolError, "protocol error")
		return
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go client.Keepalive(ctx)
	c := &routeControl{rt: r, client: client, upstream: upstream}
	if r.cfg.Record != nil {
		c.record = r.cfg.Record(caller)
	}
	fromRex := make(chan error, 1)
	go func() { fromRex <- c.fromRex(ctx) }()
	fromClient := make(chan error, 1)
	go func() { fromClient <- c.fromClient(ctx) }()
	select {
	case err := <-fromRex:
		rexrelay.CloseAs(client, err)
	case err := <-fromClient:
		rexrelay.CloseAs(upstream, err)
	}
}

// routeControl is one client's control connection through the route.
type routeControl struct {
	rt       *Runtime
	client   *rexrelay.Client
	upstream *websocket.Conn
	// record is nil where nothing is recorded.
	record ClientRecorder
	// seq is the seq of the last event passed to the client, which a
	// refusal's response names, as rex's own would.
	seq atomic.Int64
}

// fromRex passes rex's messages to the client, noting each event's seq.
func (c *routeControl) fromRex(ctx context.Context) error {
	for {
		kind, message, err := c.upstream.Read(ctx)
		if err != nil {
			return err
		}
		var head struct {
			Type string `json:"type"`
			Seq  int64  `json:"seq"`
		}
		if json.Unmarshal(message, &head) == nil && head.Type == "event" {
			c.seq.Store(head.Seq)
		}
		if err := c.client.Write(ctx, kind, message); err != nil {
			return err
		}
	}
}

// fromClient passes the client's hello, then its requests, to rex, answering
// those the route refuses itself: every method but those rexrelay.Forwarded
// names, and a block.method naming a block method it does not
// (rexrelay.Refused). Every message is passed on as the route read it, re-encoded
// (rexrelay.Canonical): rex is never handed one it could read differently,
// by a repeated or differently cased key, from what the route checked and
// recorded.
func (c *routeControl) fromClient(ctx context.Context) error {
	first := true
	for {
		kind, message, err := c.client.Read(ctx)
		if err != nil {
			return err
		}
		if kind != websocket.MessageText {
			return closeProtocol(c.client, websocket.StatusUnsupportedData)
		}
		if first {
			first = false
			hello, ok := rexrelay.CanonicalHello(message)
			if !ok {
				return closeProtocol(c.client, websocket.StatusProtocolError)
			}
			if err := c.upstream.Write(ctx, websocket.MessageText, hello); err != nil {
				return err
			}
			continue
		}
		request, ok := rexrelay.ReadRequest(message)
		if !ok {
			return closeProtocol(c.client, websocket.StatusProtocolError)
		}
		if reason, refused := rexrelay.Refused(request); refused {
			if err := c.refuse(ctx, request.ID, reason); err != nil {
				return err
			}
			continue
		}
		forward, err := json.Marshal(request)
		if err != nil {
			return closeProtocol(c.client, websocket.StatusProtocolError)
		}
		c.recordInput(ctx, request)
		c.recordClose(ctx, request)
		if err := c.upstream.Write(ctx, websocket.MessageText, forward); err != nil {
			return err
		}
	}
}

// refuse answers a request the route does not pass to rex.
func (c *routeControl) refuse(ctx context.Context, id, reason string) error {
	response, err := json.Marshal(map[string]any{
		"type": "response", "id": id, "seq": c.seq.Load(),
		"error": map[string]any{"code": rexrelay.NotSupported, "message": reason, "status": http.StatusNotImplemented},
	})
	if err != nil {
		return err
	}
	return c.client.Write(ctx, websocket.MessageText, response)
}

// errClosedByRoute is a client connection the route closed for breaking the
// protocol.
var errClosedByRoute = errors.New("the Rex route closed the client's connection")

func closeProtocol(conn rexrelay.Conn, status websocket.StatusCode) error {
	_ = conn.Close(status, "protocol error")
	return errClosedByRoute
}

// The terminal write method, by its full name and as block.method may name
// it.
const terminalWrite = rexrelay.TerminalCreator + ".write"

// recordInput records what a request types into a terminal, as the exec's
// input (ADR 26-12-08-817 §4): a terminal write, a paste, or a key.
// It reads the payload by exact keys, as rex does, from the canonical form
// the route passes on (rexrelay.ReadRequest).
func (c *routeControl) recordInput(ctx context.Context, req rexrelay.Request) {
	if len(req.Payload) == 0 {
		return
	}
	var call any
	if json.Unmarshal(req.Payload, &call) != nil {
		return
	}
	block := rexrelay.LookupString(call, "block_id")
	var typed string
	switch req.Method {
	case terminalWrite:
		typed = rexrelay.LookupString(call, "args", "data")
	case "block.method":
		if method := rexrelay.LookupString(call, "method"); method == terminalWrite || method == "write" {
			typed = rexrelay.LookupString(call, "args", "data")
		}
	case "block.event":
		switch rexrelay.LookupString(call, "event", "type") {
		case "paste":
			typed = rexrelay.LookupString(call, "event", "payload", "text")
		case "key":
			typed = keyInput(rexrelay.Lookup(call, "event", "payload"))
		}
	case "client.key":
		typed = keyInput(rexrelay.Lookup(call, "key"))
		if typed != "" && block == "" {
			// The key goes to the session's focused block.
			focused, err := c.rt.focusedBlock(ctx, rexrelay.LookupString(call, "session_id"))
			if err != nil {
				slog.Debug("find the focused rex block a key went to", "error", err)
				return
			}
			block = focused
		}
	}
	if typed == "" || block == "" {
		return
	}
	run := c.rt.runInBlock(block)
	if run == nil {
		return
	}
	// A client typing is a client acting on the run, as an attach's input
	// is (ADR 0124).
	run.mu.Lock()
	run.accessAt = time.Now().UTC()
	run.mu.Unlock()
	run.noteInput()
	if c.record != nil {
		c.record.Input(ctx, run.unit, []byte(typed))
	}
}

// recordClose records a request that closes blocks as a stop requested of the
// exec in each: rex ends the run itself, so the exec API never hears who asked
// (ADR 26-12-21-903 §4). It is recorded before rex is asked, as the exec API
// records a stop, so a close whose run is gone by the time rex answers still
// names who closed it. A close rex then refuses is on the trail as asked for,
// with no exit after it.
func (c *routeControl) recordClose(ctx context.Context, req rexrelay.Request) {
	switch req.Method {
	case "block.close", "session.close_window", "session.close_layer":
	default:
		return
	}
	if c.record == nil {
		return
	}
	var call any
	if json.Unmarshal(req.Payload, &call) != nil {
		return
	}
	blocks := []string{rexrelay.LookupString(call, "block_id")}
	if req.Method != "block.close" || blocks[0] == "" {
		view, err := c.rt.sessionView(ctx, rexrelay.LookupString(call, "session_id"))
		if err != nil {
			slog.Warn("a Rex client's close is not on the execs' trails: rex did not say which blocks it closes", "method", req.Method, "error", err)
			return
		}
		window := rexrelay.LookupString(call, "window_id")
		switch req.Method {
		case "block.close":
			blocks = []string{view.focusedBlock(window)}
		case "session.close_window":
			blocks = view.windowBlocks(window)
		case "session.close_layer":
			blocks = view.layerBlocks(rexrelay.LookupString(call, "layer_id"))
		}
	}
	for _, block := range blocks {
		if run := c.rt.runInBlock(block); run != nil {
			c.record.Close(ctx, run.unit)
		}
	}
}

// keyBytes are what a terminal sends, in its default encoding, for a key
// that types no text.
var keyBytes = map[string]string{
	"enter": "\r", "numpad_enter": "\r", "tab": "\t", "backspace": "\x7f", "escape": "\x1b",
	"arrow_up": "\x1b[A", "arrow_down": "\x1b[B", "arrow_right": "\x1b[C", "arrow_left": "\x1b[D",
	"home": "\x1b[H", "end": "\x1b[F", "insert": "\x1b[2~", "delete": "\x1b[3~",
	"page_up": "\x1b[5~", "page_down": "\x1b[6~",
}

// keyInput is what a key event typed, as the exec's input: its text, or,
// for a key that types none (Enter, an arrow, Ctrl+C), the bytes a
// terminal sends for it in its default encoding, so a transcript shows the
// Enter that ran a command and the Ctrl+C that stopped one. A program that
// turned on another key encoding receives other bytes; the transcript
// records the key all the same. Nothing on a key's release.
func keyInput(event any) string {
	if rexrelay.LookupString(event, "action") == "release" {
		return ""
	}
	key := rexrelay.LookupString(event, "key")
	mods := strings.Split(rexrelay.LookupString(event, "mods"), "+")
	if letter, ok := strings.CutPrefix(key, "key_"); ok && len(letter) == 1 && letter[0] >= 'a' && letter[0] <= 'z' && slices.Contains(mods, "ctrl") {
		return string(rune(letter[0] - 'a' + 1))
	}
	if text := rexrelay.LookupString(event, "text"); text != "" {
		return text
	}
	if key == "tab" && slices.Contains(mods, "shift") {
		return "\x1b[Z"
	}
	return keyBytes[key]
}

// runInBlock is the live run in a block, if the agent keeps one.
func (r *Runtime) runInBlock(block string) *Run {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, run := range r.runs {
		if run.block == block {
			return run
		}
	}
	return nil
}

// focusedBlock is the block a session's active window focuses.
func (r *Runtime) focusedBlock(ctx context.Context, sessionID string) (string, error) {
	view, err := r.sessionView(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if block := view.focusedBlock(""); block != "" {
		return block, nil
	}
	return "", errors.New("the session has no active window")
}

// sessionView is what the route reads of a session's layout: its windows,
// each one's layers, and the blocks in them.
type sessionView struct {
	ActiveWindowID string       `json:"active_window_id"`
	Windows        []windowView `json:"windows"`
}

type windowView struct {
	WindowID       string      `json:"window_id"`
	FocusedBlockID string      `json:"focused_block_id"`
	Layers         []layerView `json:"layers"`
}

type layerView struct {
	LayerID string `json:"layer_id"`
	Blocks  []struct {
		BlockID string `json:"block_id"`
	} `json:"blocks"`
}

func (l layerView) blockIDs() []string {
	ids := make([]string, 0, len(l.Blocks))
	for _, block := range l.Blocks {
		ids = append(ids, block.BlockID)
	}
	return ids
}

// sessionView reads a session's layout from rex; an empty sessionID is the
// box's session.
func (r *Runtime) sessionView(ctx context.Context, sessionID string) (sessionView, error) {
	var view sessionView
	current, err := r.connected()
	if err != nil {
		return view, err
	}
	if sessionID == "" {
		sessionID = current.id
	}
	err = current.ctl.call(ctx, "session.view", map[string]any{"session_id": sessionID}, &view)
	return view, err
}

// window is the window named by id, or the active one where id is empty. The
// zero window, with no blocks, is one the session does not have.
func (v sessionView) window(id string) windowView {
	if id == "" {
		id = v.ActiveWindowID
	}
	for _, window := range v.Windows {
		if window.WindowID == id {
			return window
		}
	}
	return windowView{}
}

func (v sessionView) focusedBlock(windowID string) string { return v.window(windowID).FocusedBlockID }

func (v sessionView) windowBlocks(windowID string) []string {
	var ids []string
	for _, layer := range v.window(windowID).Layers {
		ids = append(ids, layer.blockIDs()...)
	}
	return ids
}

func (v sessionView) layerBlocks(layerID string) []string {
	for _, window := range v.Windows {
		for _, layer := range window.Layers {
			if layer.LayerID == layerID {
				return layer.blockIDs()
			}
		}
	}
	return nil
}

// ServeData carries a Rex client's data connection onto the box's
// rex-server, as it is, with the subprotocol the client asked for.
func (r *Runtime) ServeData(w http.ResponseWriter, req *http.Request) {
	if !r.serving(req.Context()) {
		http.Error(w, "Rex is not running in this discobox", http.StatusServiceUnavailable)
		return
	}
	ctx := req.Context()
	upstream, response, err := websocket.Dial(ctx, "ws://rex/api/data", &websocket.DialOptions{
		HTTPClient: unixHTTPClient(r.cfg.Socket, 0), Subprotocols: rexrelay.Subprotocols(req),
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		slog.Warn("open a Rex data connection for a client", "error", err)
		http.Error(w, "Rex is not answering in this discobox", http.StatusBadGateway)
		return
	}
	defer func() { _ = upstream.CloseNow() }()
	upstream.SetReadLimit(rexrelay.MaxDataMessage)
	var protocols []string
	if chosen := upstream.Subprotocol(); chosen != "" {
		protocols = []string{chosen}
	}
	client := rexrelay.Accept(w, req, protocols, rexrelay.MaxDataMessage)
	if client == nil {
		return
	}
	defer func() { _ = client.CloseNow() }()
	relay(ctx, client, upstream)
}

// relay passes messages both ways between a client and rex until one side
// ends, then ends the other the same way.
func relay(ctx context.Context, client *rexrelay.Client, upstream *websocket.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go client.Keepalive(ctx)
	fromRex := make(chan error, 1)
	go func() { fromRex <- rexrelay.Copy(ctx, client, upstream) }()
	fromClient := make(chan error, 1)
	go func() { fromClient <- rexrelay.Copy(ctx, upstream, client) }()
	select {
	case err := <-fromRex:
		rexrelay.CloseAs(client, err)
	case err := <-fromClient:
		rexrelay.CloseAs(upstream, err)
	}
}
