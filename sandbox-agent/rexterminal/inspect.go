package rexterminal

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/rexproto"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

func (s *Service) inspect(ctx context.Context, client string, call rexproto.Call) (any, *rexproto.Error) {
	exec, found := s.current(client)
	if !found {
		return nil, unavailable()
	}
	switch call.Method {
	case "process":
		result := fields{"last_exit": nil}
		if exec.ExitCode != nil {
			result["last_exit"] = fields{"exit_code": *exec.ExitCode, "error": exec.Error}
		}
		if exec.PID > 0 && len(exec.Command) != 0 {
			child := fields{"pid": exec.PID, "user_id": 0, "name": filepath.Base(exec.Command[0]), "cwd": exec.Workdir}
			if exec.User != nil {
				if exec.User.UID != nil {
					child["user_id"] = *exec.User.UID
				}
				if exec.User.Name != "" {
					child["user"] = exec.User.Name
				}
			}
			result["child"] = child
		}
		return result, nil
	case "pwd":
		return fields{"pwd": exec.Workdir}, nil
	case "program_status":
		records := []fields{}
		status, err := s.execs.ProgramStatus(ctx, exec.ID)
		if err != nil {
			return nil, unavailable()
		}
		if status != nil {
			records = append(records, fields{
				"id": "", "state": status.State, "kind": status.Kind, "progress": status.Progress,
				"app": status.App, "title": status.Title, "msg": status.Msg, "updated_at": status.ReportedAt,
			})
		}
		return fields{"records": records}, nil
	case "format", "input_mode", "modes", "size", "title":
		return s.inspectScreen(ctx, client, exec, call)
	default:
		return nil, rexproto.Failure("method_not_found", "unknown primary terminal method", http.StatusNotFound)
	}
}

func (s *Service) inspectScreen(ctx context.Context, client string, exec execs.Exec, call rexproto.Call) (any, *rexproto.Error) {
	var format struct {
		Format   string
		Trim     bool
		MaxBytes int `json:"max_bytes"`
	}
	scrollback := 0
	if call.Method == "format" {
		if len(call.Args) != 0 && json.Unmarshal(call.Args, &format) != nil {
			return nil, rexproto.InvalidArguments()
		}
		if format.Format != "" && format.Format != "text" {
			return nil, rexproto.Failure("not_supported", "only text terminal capture is available", http.StatusNotImplemented)
		}
		scrollback = shimruntime.DefaultScrollbackLines
	}
	screen, err := s.execs.Screen(ctx, exec.ID, scrollback)
	if err != nil {
		return nil, unavailable()
	}
	switch call.Method {
	case "size":
		size := terminalSize{Columns: uint16(screen.Cols), Rows: uint16(screen.Rows)}
		if stream := s.lookup(client); stream != nil {
			stream.mu.Lock()
			size.CellWidthPx, size.CellHeightPx = stream.size.CellWidthPx, stream.size.CellHeightPx
			stream.mu.Unlock()
		}
		return fields{
			"columns": size.Columns, "rows": size.Rows, "cell_width_px": size.CellWidthPx,
			"cell_height_px": size.CellHeightPx, "owner": s.resizeOwner(), "desired": []any{},
		}, nil
	case "title":
		return fields{"title": screen.Title}, nil
	case "input_mode":
		if screen.InputMode == nil {
			return nil, rexproto.Failure("not_supported", "PTY input modes are unavailable", http.StatusNotImplemented)
		}
		return screen.InputMode, nil
	case "modes":
		active := "primary"
		if screen.AltScreen {
			active = "alternate"
		}
		modes := make([]fields, 0, len(screen.PrivateModes))
		for _, number := range []int{1, 9, 25, 1000, 1002, 1003, 1004, 1006, 1007, 2004} {
			if enabled, known := screen.PrivateModes[number]; known {
				modes = append(modes, fields{"name": ansiModeName[number], "number": number, "set": enabled})
			}
		}
		return fields{"screen": active, "modes": modes}, nil
	default:
		content := strings.Join(append(screen.Scrollback, screen.Lines...), "\n")
		if format.Trim {
			content = strings.TrimRight(content, "\n")
		}
		if len(content) > rexproto.MaxMessage/8 || (format.MaxBytes > 0 && len(content) > format.MaxBytes) {
			return nil, rexproto.Failure("not_supported", "terminal capture requires continuation", http.StatusNotImplemented)
		}
		return fields{"content": strings.ToValidUTF8(content, string(utf8.RuneError))}, nil
	}
}

var ansiModeName = map[int]string{
	1: "cursor_keys", 9: "mouse_x10", 25: "cursor_visible", 1000: "normal_mouse_tracking",
	1002: "button_event_mouse", 1003: "any_event_mouse", 1004: "focus_event", 1006: "sgr_mouse",
	1007: "alt_scroll", 2004: "bracketed_paste",
}
