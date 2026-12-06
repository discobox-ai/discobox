package rex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
)

type arguments struct {
	SessionID          string          `json:"session_id"`
	BlockIDs           []string        `json:"block_ids"`
	Mode               string          `json:"mode"`
	BlockID            string          `json:"block_id"`
	WindowID           string          `json:"window_id"`
	PreferredSessionID string          `json:"preferred_session_id"`
	AttachSessionIDs   []string        `json:"attach_session_ids"`
	DataTickets        []ticketRequest `json:"data_tickets"`
	DataRefID          string          `json:"data_ref_id"`
	Subprotocol        string          `json:"subprotocol"`
	Kinds              []string        `json:"kinds"`
	Queries            []string        `json:"queries"`
	Scope              struct {
		Session string `json:"session"`
	} `json:"scope"`
	Key    json.RawMessage `json:"key"`
	Method string          `json:"method"`
	Args   json.RawMessage `json:"args"`
	Event  json.RawMessage `json:"event"`
}

var (
	badArguments   = &rpcError{"bad_request", "invalid Rex arguments", http.StatusBadRequest}
	missingSession = &rpcError{"session_not_found", "discobox session not found", http.StatusNotFound}
	missingBlock   = &rpcError{"not_found", "primary terminal block not found", http.StatusNotFound}
	notAttached    = &rpcError{"conflict", "attach to the session first", http.StatusConflict}
)

func (c *control) call(ctx context.Context, req request) (any, *rpcError) {
	var args arguments
	if len(req.Payload) > 0 && json.Unmarshal(req.Payload, &args) != nil {
		return nil, badArguments
	}

	switch req.Method {
	case "server.version":
		return fields{"rex_version": "1.0.1", "platform": runtime.GOOS + "_" + runtime.GOARCH, "dirty": false, "api_revision": apiRevision}, nil
	case "server.whoami":
		return fields{"principal": fields{"kind": "anonymous", "transport": "tcp", "display": c.user.id}}, nil
	case "help.all":
		return catalog(), nil
	case "client.keymap":
		return fields{"bindings": []any{}, "diagnostics": []any{}, "actions": []any{}, "config": fields{"generation": 1, "hash": ""}}, nil
	case "client.set_label":
		return fields{}, nil
	case "hosts.list":
		return fields{"hosts": []any{}, "hash": ""}, nil
	case "block_creator.list":
		return fields{"creators": []fields{creator()}}, nil
	}

	if !slices.Contains(controlMethods, req.Method) && !strings.HasPrefix(req.Method, terminalCreator+".") {
		return nil, unknownMethod(req.Method)
	}
	sessions, err := c.sessions(ctx)
	if err != nil {
		return nil, &rpcError{"internal_error", "could not list project discoboxes", http.StatusInternalServerError}
	}
	list := fields{"sessions": sessions}
	switch req.Method {
	case "server.status":
		return c.status(len(sessions)), nil
	case "session.list", "session.attach_all":
		return list, nil
	case "session.bootstrap":
		return c.bootstrap(sessions, args, list)
	case "target.resolve":
		return c.resolve(sessions, args), nil
	}

	s, found := findSession(sessions, args.SessionID)
	if !found {
		return nil, missingSession
	}
	switch req.Method {
	case "session.attach":
		c.markAttached(s.ID)
		return fields{"client_id": c.id, "view": s.view(c.hostID())}, nil
	case "session.detach":
		c.detach(s.ID)
		return fields{}, nil
	case "session.view":
		return s.view(c.hostID()), nil
	case "session.list_clients":
		return fields{"clients": []any{}}, nil
	case "session.list_blocks":
		return fields{"blocks": []fields{s.placedBlock(c.hostID())}}, nil
	case "session.focus_window":
		if args.WindowID != namedID("window", s.sandboxID) {
			return nil, &rpcError{"not_found", "window not found", http.StatusNotFound}
		}
		return fields{"revision": s.revision}, nil
	}

	if req.Method == "session.own_block" || req.Method == "session.disown_block" {
		if !c.isAttached(s.ID) {
			return nil, notAttached
		}
		for _, block := range args.BlockIDs {
			if block != s.blockID() {
				return nil, badArguments
			}
		}
		mode := args.Mode
		if req.Method == "session.disown_block" {
			mode = "release"
		} else if mode != "request" && mode != "take" {
			return nil, badArguments
		}
		payload, err := json.Marshal(fields{"mode": mode})
		if err != nil {
			return nil, badArguments
		}
		result, failure := c.terminalMethod(ctx, s, "claim", payload)
		if failure != nil {
			return nil, failure
		}
		var reply struct{ Owner any }
		if err := json.Unmarshal(result, &reply); err != nil {
			return nil, &rpcError{"internal_error", "invalid block ownership reply", http.StatusBadGateway}
		}
		return fields{"blocks": []fields{{"block_id": s.blockID(), "owner": reply.Owner}}}, nil
	}
	if req.Method == "client.key" {
		if !c.isAttached(s.ID) {
			return nil, notAttached
		}
		if args.BlockID != "" && args.BlockID != s.blockID() {
			return nil, missingBlock
		}
		event, err := json.Marshal(fields{"type": "key", "payload": args.Key})
		if err != nil {
			return nil, badArguments
		}
		if _, failure := c.terminalMethod(ctx, s, "event", event); failure != nil {
			return nil, failure
		}
		return fields{"handled": true}, nil
	}
	if args.BlockID != s.blockID() {
		return nil, missingBlock
	}
	switch req.Method {
	case "session.focus_block":
		return fields{"revision": s.revision}, nil
	case "session.describe_block":
		return fields{"block": s.placedBlock(c.hostID()), "api": creator()["api"]}, nil
	}
	if !c.isAttached(s.ID) {
		return nil, notAttached
	}
	switch req.Method {
	case "data.connect":
		if args.DataRefID != "terminal" || (args.Subprotocol != "" && args.Subprotocol != dataProtocol) {
			return nil, badArguments
		}
		return c.ticket(s)
	case "block.method":
		return c.terminalMethod(ctx, s, strings.TrimPrefix(args.Method, terminalCreator+"."), args.Args)
	case "block.event":
		return c.terminalMethod(ctx, s, "event", args.Event)
	default:
		return c.terminalMethod(ctx, s, strings.TrimPrefix(req.Method, terminalCreator+"."), args.Args)
	}
}

func unknownMethod(name string) *rpcError {
	return &rpcError{"method_not_found", fmt.Sprintf("no handler for method %q", name), http.StatusNotFound}
}

func (c *control) bootstrap(sessions []session, args arguments, list fields) (any, *rpcError) {
	out := fields{
		"client_id": c.id, "server_status": c.status(len(sessions)),
		"attach_all": list, "selected_session": nil,
	}
	var selected []session
	if args.AttachSessionIDs != nil {
		views := make([]fields, 0, len(sessions))
		for _, id := range args.AttachSessionIDs {
			if s, found := findSession(sessions, id); found && !slices.ContainsFunc(selected, func(other session) bool { return other.ID == id }) {
				selected = append(selected, s)
				views = append(views, c.sessionView(s))
			}
		}
		out["attached_sessions"] = views
	} else if len(sessions) > 0 {
		s, found := findSession(sessions, args.PreferredSessionID)
		if !found {
			s = sessions[0]
		}
		selected = []session{s}
		out["selected_session"] = c.sessionView(s)
	}
	if len(args.DataTickets) > 8 {
		return nil, badArguments
	}
	tickets := make([]fields, 0, len(selected))
	for _, s := range selected {
		c.markAttached(s.ID)
		for _, filter := range args.DataTickets {
			if filter.CreatorName != terminalCreator || filter.DataRefID != "terminal" ||
				(filter.Subprotocol != "" && filter.Subprotocol != dataProtocol) {
				continue
			}
			ticket, failure := c.ticket(s)
			if failure != nil {
				return nil, failure
			}
			ticket["session_id"], ticket["block_id"] = s.ID, s.blockID()
			ticket["data_ref_id"], ticket["subprotocol"] = "terminal", dataProtocol
			tickets = append(tickets, ticket)
			break
		}
	}
	if len(args.DataTickets) != 0 {
		out["data_tickets"] = tickets
	}
	return out, nil
}

func (c *control) resolve(sessions []session, args arguments) fields {
	results := make([]fields, 0, len(args.Queries))
	for _, query := range args.Queries {
		matches := make([]fields, 0, 1)
		for _, s := range sessions {
			if slices.Contains(args.Kinds, "session") &&
				(query == "" || strings.EqualFold(s.Label, query) || strings.HasSuffix(s.ID, query) || s.blockID() == query) {
				matches = append(matches, fields{"kind": "session", "session_id": s.ID, "label": s.Label})
				if query == "" {
					break
				}
			}
			if slices.Contains(args.Kinds, "block") && (args.Scope.Session == "" || args.Scope.Session == s.ID || strings.EqualFold(args.Scope.Session, s.Label)) &&
				(query == "" || query == "default" || strings.HasSuffix(s.blockID(), query) || strings.EqualFold(query, "Primary Terminal")) {
				matches = append(matches, fields{"kind": "block", "session_id": s.ID, "window_id": namedID("window", s.sandboxID), "block_id": s.blockID(), "label": "Primary Terminal"})
				if query == "" || query == "default" {
					break
				}
			}
		}
		result := fields{"query": query, "status": "not_found"}
		switch len(matches) {
		case 0:
		case 1:
			result["status"], result["target"] = "resolved", matches[0]
		default:
			result["status"], result["candidates"] = "ambiguous", matches
		}
		results = append(results, result)
	}
	return fields{"results": results}
}
