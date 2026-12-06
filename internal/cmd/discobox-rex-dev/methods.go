package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
)

func help() fields {
	methods := []struct{ name, description string }{
		{"block_creator.list", "List available block creators."},
		{"client.keymap", "Get client key bindings."},
		{"client.set_label", "Set the current connection's label."},
		{"help.all", "List the development server's methods."},
		{"hosts.list", "List saved hosts."},
		{"server.status", "Get development server status."},
		{"server.version", "Get the server's wire protocol revision."},
		{"server.whoami", "Get the identity of the current connection."},
		{"session.attach", "Open a session view."},
		{"session.attach_all", "List available sessions on this connection."},
		{"session.bootstrap", "List sessions and open an initial session view."},
		{"session.detach", "Leave a session view."},
		{"session.list", "List synthetic discobox sessions."},
		{"session.list_blocks", "List blocks in a session."},
		{"session.list_clients", "List clients in a session."},
		{"session.view", "Get a session's current view."},
		{"target.resolve", "Resolve synthetic sessions by ID or label."},
	}
	catalog := make([]fields, 0, len(methods))
	for _, method := range methods {
		catalog = append(catalog, fields{
			"name": method.name, "description": method.description,
			"invoke": fields{"method": method.name},
		})
	}
	return fields{
		"http":    fields{"help_path": "/api/help", "control_path": "/api/control"},
		"methods": catalog, "block_types": []any{},
	}
}

func (s *server) call(clientID string, req request) (any, *rpcError) {
	var args struct {
		SessionID          string   `json:"session_id"`
		PreferredSessionID string   `json:"preferred_session_id"`
		AttachSessionIDs   []string `json:"attach_session_ids"`
	}
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &args); err != nil {
			return nil, &rpcError{"bad_request", "invalid request payload", http.StatusBadRequest}
		}
	}
	empty := []any{}
	sessions := fields{"sessions": s.sessions}

	switch req.Method {
	case "help.all":
		catalog := help()
		delete(catalog, "http")
		return catalog, nil
	case "target.resolve":
		return s.resolveTargets(req.Payload)
	case "server.version":
		// Use a Rex-shaped release version for client compatibility checks.
		return fields{"rex_version": "1.0.1", "platform": runtime.GOOS + "_" + runtime.GOARCH, "dirty": false, "api_revision": apiRevision}, nil
	case "server.status":
		return s.status, nil
	case "server.whoami":
		return fields{"principal": fields{"kind": "anonymous", "transport": "tcp", "display": "anonymous"}}, nil
	case "session.list", "session.attach_all":
		return sessions, nil
	case "session.bootstrap":
		var selected any
		if args.AttachSessionIDs == nil {
			candidate, found := s.findSession(args.PreferredSessionID)
			if !found {
				candidate = s.sessions[0]
			}
			selected = fields{"session": candidate, "view": candidate.view()}
		} else {
			for _, id := range args.AttachSessionIDs {
				if candidate, found := s.findSession(id); found {
					selected = fields{"session": candidate, "view": candidate.view()}
					break
				}
			}
		}
		return fields{"client_id": clientID, "server_status": s.status, "attach_all": sessions, "selected_session": selected}, nil
	case "session.attach", "session.view", "session.list_blocks", "session.list_clients", "session.detach":
		selected, found := s.findSession(args.SessionID)
		if !found {
			return nil, &rpcError{"session_not_found", "session not found", http.StatusNotFound}
		}
		switch req.Method {
		case "session.attach":
			return fields{"client_id": clientID, "view": selected.view()}, nil
		case "session.view":
			return selected.view(), nil
		case "session.list_blocks":
			return fields{"blocks": empty}, nil
		case "session.list_clients":
			return fields{"clients": empty}, nil
		default:
			return fields{}, nil
		}
	case "block_creator.list":
		return fields{"creators": empty}, nil
	case "hosts.list":
		return fields{"hosts": empty, "hash": ""}, nil
	case "client.keymap":
		return fields{"bindings": empty, "diagnostics": empty, "actions": empty, "config": s.status["config"]}, nil
	case "client.set_label":
		return fields{}, nil
	default:
		return nil, &rpcError{"method_not_found", fmt.Sprintf("no handler for method %q", req.Method), http.StatusNotFound}
	}
}

func (s *server) findSession(id string) (session, bool) {
	for _, candidate := range s.sessions {
		if candidate.ID == id {
			return candidate, true
		}
	}
	return session{}, false
}

func (s *server) resolveTargets(payload json.RawMessage) (any, *rpcError) {
	var args struct {
		Kinds   []string `json:"kinds"`
		Queries []string `json:"queries"`
	}
	if err := json.Unmarshal(payload, &args); err != nil || len(args.Kinds) == 0 || args.Queries == nil {
		return nil, &rpcError{"bad_request", "target resolution requires kinds and queries", http.StatusBadRequest}
	}

	results := make([]fields, 0, len(args.Queries))
	for _, query := range args.Queries {
		result := fields{"query": query, "status": "not_found"}
		if slices.Contains(args.Kinds, "session") {
			for _, candidate := range s.sessions {
				if query == "" || strings.EqualFold(candidate.Label, query) || strings.HasSuffix(candidate.ID, query) {
					result["status"] = "resolved"
					result["target"] = fields{"kind": "session", "session_id": candidate.ID, "label": candidate.Label}
					break
				}
			}
		}
		results = append(results, result)
	}
	return fields{"results": results}, nil
}
