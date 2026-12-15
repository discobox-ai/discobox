package rexproject

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

// A data connection carries no session ID, only the ticket a control call
// handed out, or, to resume, the token of the stream's last welcome: both
// are 16 bytes a box's rex chose, with no room to say which box. So the
// endpoint hands the client tickets and tokens of its own, each standing for
// a box's, and finds the box by them.

// The data handshake's messages (rex's "Data Connections").
const (
	dataHello   = 0x01
	dataResume  = 0x02
	dataWelcome = 0x81
	dataReject  = 0x82

	helloSize   = 17
	resumeSize  = 25
	welcomeSize = 32

	rejectUnknown   = 0x01
	rejectMalformed = 0x05
	rejectFailed    = 0x06
)

// ticketLife is how long a box's ticket works, as rex has it.
const ticketLife = time.Minute

// maxStreamKeep bounds how long the endpoint holds a stream's token after
// its connection ends, whatever its box's rex says it keeps the stream for.
const maxStreamKeep = 10 * time.Minute

// ticket is a box's data ticket, as the endpoint handed it out.
type ticket struct {
	caller    caller
	sandboxID string
	// boxTicket is the box's ticket, decoded.
	boxTicket []byte
	expires   time.Time
}

// stream is a data stream a client may resume: its box, and the box's token
// from the stream's last welcome.
type stream struct {
	caller    caller
	sandboxID string
	boxToken  []byte
	// expires is when the token stops working: zero while the stream has a
	// connection.
	expires time.Time
}

// issueTickets is a box's answer with each data ticket in it the endpoint's,
// standing for the box's.
func (u *upstream) issueTickets(payload json.RawMessage) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var failed error
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			if boxTicket, ok := v["ticket"].(string); ok {
				ours, err := u.c.e.issueTicket(u.c.caller, u.box.ID, boxTicket)
				if err != nil {
					failed = err
				}
				v["ticket"] = ours
			}
			for _, field := range v {
				walk(field)
			}
		}
	}
	walk(value)
	if failed != nil {
		return nil, failed
	}
	return json.Marshal(value)
}

var errTooMany = errors.New("too many data tickets or streams are pending")

// issueTicket hands out a ticket standing for a box's. A project holds at
// most maxPending, so what one project's boxes hand out uses up no other's.
func (e *Endpoint) issueTicket(who caller, sandboxID, boxTicket string) (string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(boxTicket)
	if err != nil || len(decoded) != 16 {
		return "", errors.New("the box's rex handed out a ticket that is not 16 bytes")
	}
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	tickets := e.pendingLocked(who.projectID).tickets
	if len(tickets) >= maxPending {
		for id, t := range tickets {
			if !now.Before(t.expires) {
				delete(tickets, id)
			}
		}
		if len(tickets) >= maxPending {
			return "", errTooMany
		}
	}
	id := newToken()
	tickets[id] = &ticket{caller: who, sandboxID: sandboxID, boxTicket: decoded, expires: now.Add(ticketLife)}
	return id, nil
}

// takeTicket is the ticket a client presents, used up whether or not it is
// good, as rex uses up its own.
func (e *Endpoint) takeTicket(id []byte, who caller) (*ticket, bool) {
	key := base64.RawURLEncoding.EncodeToString(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.projects[who.projectID]
	if !ok {
		return nil, false
	}
	t, ok := p.tickets[key]
	delete(p.tickets, key)
	e.forgetLocked(who.projectID)
	return t, ok && t.caller == who && time.Now().Before(t.expires)
}

// takeStream is the stream a resume's token names, for the same caller.
func (e *Endpoint) takeStream(token []byte, who caller) (*stream, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.projects[who.projectID]
	if !ok {
		return nil, false
	}
	s, ok := p.streams[string(token)]
	delete(p.streams, string(token))
	e.forgetLocked(who.projectID)
	return s, ok && s.caller == who && (s.expires.IsZero() || time.Now().Before(s.expires))
}

// keepStream holds a stream's token for its next resume, standing for the
// box's token in welcome, and returns the token. It is nil when the
// stream's project holds too many.
func (e *Endpoint) keepStream(s *stream) []byte {
	var token [16]byte
	_, _ = rand.Read(token[:])
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	streams := e.pendingLocked(s.caller.projectID).streams
	if len(streams) >= maxPending {
		for key, kept := range streams {
			if !kept.expires.IsZero() && !now.Before(kept.expires) {
				delete(streams, key)
			}
		}
		if len(streams) >= maxPending {
			return nil
		}
	}
	streams[string(token[:])] = s
	return token[:]
}

// endStream starts the time a stream whose connection ended may be resumed
// in, and forgets it after.
func (e *Endpoint) endStream(projectID string, token []byte, keep time.Duration) {
	keep = min(keep, maxStreamKeep)
	e.mu.Lock()
	if p, ok := e.projects[projectID]; ok {
		if s, ok := p.streams[string(token)]; ok {
			s.expires = time.Now().Add(keep)
		}
	}
	e.mu.Unlock()
	time.AfterFunc(keep, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		p, ok := e.projects[projectID]
		if !ok {
			return
		}
		if s, ok := p.streams[string(token)]; ok && !s.expires.IsZero() && !time.Now().Before(s.expires) {
			delete(p.streams, string(token))
			e.forgetLocked(projectID)
		}
	})
}

// serveData serves one data connection: its handshake names the box, by a
// ticket or a stream's token of the endpoint's, and the rest is the box's
// stream, passed through.
func (e *Endpoint) serveData(w http.ResponseWriter, r *http.Request) {
	conn := rexrelay.Accept(w, r, rexrelay.Subprotocols(r), rexrelay.MaxDataMessage)
	if conn == nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	ctx := r.Context()
	if principal, _ := auth.PrincipalFromContext(ctx); !principal.Expires.IsZero() {
		// A stream lasts no longer than the credential it was opened with,
		// as a control connection does; it is kept to resume, with a new
		// one.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, principal.Expires)
		defer cancel()
	}
	helloCtx, cancel := context.WithTimeout(ctx, handshakeWait)
	kind, hello, err := conn.Read(helloCtx)
	cancel()
	if err != nil {
		return
	}
	who := callerOf(r)
	var sandboxID string
	var boxHello []byte
	switch {
	case kind == websocket.MessageBinary && len(hello) >= helloSize && hello[0] == dataHello:
		t, ok := e.takeTicket(hello[1:helloSize], who)
		if !ok {
			reject(ctx, conn, rejectUnknown, websocket.StatusPolicyViolation)
			return
		}
		sandboxID, boxHello = t.sandboxID, append([]byte{dataHello}, t.boxTicket...)
	case kind == websocket.MessageBinary && len(hello) >= resumeSize && hello[0] == dataResume:
		s, ok := e.takeStream(hello[1:17], who)
		if !ok {
			reject(ctx, conn, rejectUnknown, websocket.StatusPolicyViolation)
			return
		}
		sandboxID = s.sandboxID
		boxHello = append(append([]byte{dataResume}, s.boxToken...), hello[17:resumeSize]...)
	default:
		reject(ctx, conn, rejectMalformed, websocket.StatusProtocolError)
		return
	}

	var protocols []string
	if chosen := conn.Subprotocol(); chosen != "" {
		protocols = []string{chosen}
	}
	// The box handed out the ticket or the stream: it is running, or the
	// stream is gone with it. A data connection starts no box.
	box, release, err := e.boxes.Dial(ctx, who.projectID, sandboxID, rexrelay.DataPath, protocols, false)
	if err != nil {
		logged(Box{ID: sandboxID}, err)
		reject(ctx, conn, rejectFailed, websocket.StatusInternalError)
		return
	}
	defer release()
	defer func() { _ = box.CloseNow() }()
	box.SetReadLimit(rexrelay.MaxDataMessage)
	handshakeCtx, cancel := context.WithTimeout(ctx, handshakeWait)
	err = box.Write(handshakeCtx, websocket.MessageBinary, boxHello)
	var answer []byte
	if err == nil {
		_, answer, err = box.Read(handshakeCtx)
	}
	cancel()
	if err != nil {
		reject(ctx, conn, rejectFailed, websocket.StatusInternalError)
		return
	}
	if len(answer) != welcomeSize || answer[0] != dataWelcome {
		// A refusal, passed on as the box's rex made it, and its close.
		_ = conn.Write(ctx, websocket.MessageBinary, answer)
		_, _, err := box.Read(ctx)
		rexrelay.CloseAs(conn, err)
		return
	}
	token := e.keepStream(&stream{caller: who, sandboxID: sandboxID, boxToken: append([]byte(nil), answer[1:17]...)})
	if token == nil {
		reject(ctx, conn, rejectFailed, websocket.StatusTryAgainLater)
		return
	}
	keep := time.Duration(binary.LittleEndian.Uint32(answer[20:24])) * time.Millisecond
	defer e.endStream(who.projectID, token, keep)
	// The stream is its caller's from before the client hears it opened, so
	// a revoke from then on ends it (endRelays).
	ctx, cancelRelay := context.WithCancel(ctx)
	defer cancelRelay()
	defer e.holdRelay(&relay{caller: who, cancel: cancelRelay})()
	welcome := append([]byte(nil), answer...)
	copy(welcome[1:17], token)
	if err := conn.Write(ctx, websocket.MessageBinary, welcome); err != nil {
		return
	}

	go conn.Keepalive(ctx)
	fromBox := make(chan error, 1)
	go func() { fromBox <- rexrelay.Copy(ctx, conn, box) }()
	fromClient := make(chan error, 1)
	go func() { fromClient <- rexrelay.Copy(ctx, box, conn) }()
	select {
	case err := <-fromBox:
		rexrelay.CloseAs(conn, err)
	case err := <-fromClient:
		rexrelay.CloseAs(box, err)
	}
}

// reject refuses a data connection's handshake, as rex refuses one.
func reject(ctx context.Context, conn *rexrelay.Client, reason byte, status websocket.StatusCode) {
	_ = conn.Write(ctx, websocket.MessageBinary, []byte{dataReject, reason})
	_ = conn.Close(status, "data handshake rejected")
}
