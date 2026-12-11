// Package rexterminal serves the primary terminal through the Rex block protocol.
package rexterminal

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/rexproto"
	"github.com/discobox-ai/discobox/sandbox-agent/autostop"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

const operationTimeout = 5 * time.Second

type fields map[string]any

type Service struct {
	terminals  *terminal.Service
	execs      *execs.Manager
	autostop   *autostop.Policy
	mu         sync.Mutex
	streams    map[string]*stream
	claims     map[string]claim
	owner      string
	claimOrder uint64
}

func New(terminals *terminal.Service, execs *execs.Manager, autostop *autostop.Policy) *Service {
	return &Service{terminals: terminals, execs: execs, autostop: autostop, streams: make(map[string]*stream), claims: make(map[string]claim)}
}

func clientID(r *http.Request) string {
	id := r.URL.Query().Get("client")
	if !strings.HasPrefix(id, "client:") || len(id) != len("client:")+36 {
		return ""
	}
	return id
}

func (s *Service) ServeCall(w http.ResponseWriter, r *http.Request) {
	client := clientID(r)
	var call rexproto.Call
	if client == "" || json.NewDecoder(http.MaxBytesReader(w, r.Body, rexproto.MaxMessage)).Decode(&call) != nil || call.Method == "" {
		http.Error(w, "invalid terminal call", http.StatusBadRequest)
		return
	}
	payload, failure := s.call(r.Context(), client, call)
	reply := struct {
		Payload any             `json:"payload,omitempty"`
		Error   *rexproto.Error `json:"error,omitempty"`
	}{payload, failure}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(reply); err != nil {
		slog.Debug("write Rex terminal result", "error", err)
	}
}

func (s *Service) attach(ctx context.Context, replay string) (net.Conn, execs.Exec, func(), error) {
	exec, err := s.terminals.ResolvePrimary(ctx)
	if err != nil {
		return nil, execs.Exec{}, nil, err
	}
	release := s.autostop.Hold("Rex primary terminal")
	conn, audit, err := s.execs.OpenTerminalAttach(ctx, exec.ID, replay)
	if err != nil {
		release()
		return nil, execs.Exec{}, nil, err
	}
	return conn, exec, func() {
		_ = conn.Close()
		audit()
		release()
	}, nil
}

func (s *Service) lookup(client string) *stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams[client]
}
