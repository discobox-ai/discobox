package rex

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

var controlMethods = []string{
	"block.event", "block.method", "block_creator.list", "client.key", "client.keymap",
	"client.set_label", "data.connect", "help.all", "hosts.list",
	"server.status", "server.version", "server.whoami", "session.attach", "session.attach_all",
	"session.bootstrap", "session.describe_block", "session.detach", "session.disown_block", "session.focus_block",
	"session.focus_window", "session.list", "session.list_blocks", "session.list_clients",
	"session.own_block", "session.view", "target.resolve",
}

var terminalMethods = []string{
	"format", "input_mode", "modes", "process", "program_status", "pwd", "resize", "set_theme", "size", "title", "write",
}

func creator() fields {
	methods := make(fields, len(terminalMethods))
	for _, name := range terminalMethods {
		methods[name] = fields{}
	}
	return fields{
		"name": terminalCreator, "title": "Terminal", "description": "The discobox primary terminal.",
		"flavors": []fields{{"name": "shell", "flavor": terminalCreator + ".shell", "title": "Primary Terminal"}},
		"api":     fields{"methods": methods},
	}
}

func catalog() fields {
	methods := make([]fields, 0, len(controlMethods))
	for _, name := range controlMethods {
		methods = append(methods, fields{"name": name, "description": "", "invoke": fields{"method": name}})
	}
	terminal := make([]fields, 0, len(terminalMethods))
	for _, name := range terminalMethods {
		terminal = append(terminal, fields{"name": name, "description": "", "invoke": fields{"method": terminalCreator + "." + name}})
	}
	return fields{
		"methods": methods,
		"block_types": []fields{{
			"creator": terminalCreator, "flavors": []any{}, "methods": terminal,
		}},
	}
}

func (s *server) serveHelp(w http.ResponseWriter, _ *http.Request) {
	doc := catalog()
	doc["http"] = fields{"help_path": "/api/help", "control_path": "/api/control", "data_path": "/api/data"}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		slog.Debug("write Rex help", "error", err)
	}
}
