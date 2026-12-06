// discobox-rex-dev serves a synthetic project's sessions to a Rex client.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const (
	controlProtocol = "rex.control.v1"
	apiRevision     = 31
	maxMessageBytes = 1 << 20
)

type fields map[string]any

type session struct {
	ID    string `json:"session_id"`
	Label string `json:"label"`
}

func (s session) view() fields {
	return fields{"session_id": s.ID, "label": s.Label, "revision": 0}
}

type request struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Payload json.RawMessage `json:"payload"`
}

type rpcError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

type response struct {
	Type    string    `json:"type"`
	ID      string    `json:"id"`
	Seq     int       `json:"seq"`
	Payload any       `json:"payload,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type server struct {
	status   fields
	sessions []session
}

func main() {
	listen := flag.String("listen", "127.0.0.1:37298", "loopback HTTP address")
	flag.Parse()

	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatal(err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.IsLoopback() {
		log.Fatal("listen address must use a loopback IP")
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	s := newServer(listener.Addr().String())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/control", s.control)
	mux.HandleFunc("GET /api/help", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(help()); err != nil {
			log.Printf("write Rex help: %v", err)
		}
	})
	httpServer := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("Discobox Rex development server listening on http://%s", listener.Addr())
	log.Fatal(httpServer.Serve(listener))
}

func newServer(address string) *server {
	sessions := []session{
		{ID: "session:00000000-0000-4000-8000-000000000001", Label: "Discobox Rex POC — API Sandbox"},
		{ID: "session:00000000-0000-4000-8000-000000000002", Label: "Discobox Rex POC — Worker Sandbox"},
	}
	return &server{
		sessions: sessions,
		status: fields{
			"pid": os.Getpid(), "instance_id": newID(),
			"host_id": "00000000-0000-4000-8000-000000000003", "started_at": time.Now().UTC(),
			"session_count": len(sessions), "exit_empty": false, "api_revision": apiRevision,
			"config":    fields{"generation": 1, "hash": ""},
			"tailscale": fields{"state": "disabled", "allow_tailnet_members": false},
			"pairing":   fields{"state": "off"},
			"listeners": []fields{{
				"endpoint": "http://" + address, "addresses": []string{address},
				"transport": "tcp", "admission": "anonymous", "primary": true,
			}},
		},
	}
}

func (s *server) control(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{controlProtocol}})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	if conn.Subprotocol() != controlProtocol {
		_ = conn.Close(websocket.StatusPolicyViolation, "Rex control subprotocol required")
		return
	}
	conn.SetReadLimit(maxMessageBytes)
	ctx := r.Context()
	helloCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	var hello request
	err = wsjson.Read(helloCtx, conn, &hello)
	cancel()
	if err != nil || hello.Type != "hello" {
		return
	}

	clientID := "client:" + newID()
	if err := wsjson.Write(ctx, conn, fields{
		"type": "welcome", "protocol": controlProtocol,
		"limits":       fields{"max_message_bytes": maxMessageBytes},
		"client":       fields{"id": clientID, "reconnect_token": rand.Text()},
		"api_revision": apiRevision, "api_server_revision": apiRevision,
	}); err != nil {
		return
	}
	for {
		var req request
		if err := wsjson.Read(ctx, conn, &req); err != nil {
			return
		}
		if req.Type != "request" || req.ID == "" || req.Method == "" {
			_ = conn.Close(websocket.StatusPolicyViolation, "invalid Rex control request")
			return
		}
		payload, failure := s.call(clientID, req)
		if failure != nil {
			log.Printf("Rex method %q: %s", req.Method, failure.Code)
		} else {
			log.Printf("Rex method %q", req.Method)
		}
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := wsjson.Write(writeCtx, conn, response{Type: "response", ID: req.ID, Payload: payload, Error: failure})
		cancel()
		if err != nil {
			return
		}
	}
}

func newID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
