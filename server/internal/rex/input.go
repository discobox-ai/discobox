package rex

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

var terminalUnavailable = &rpcError{"conflict", "primary terminal is unavailable", http.StatusConflict}

func (c *control) terminalMethod(ctx context.Context, s session, method string, raw json.RawMessage) (any, *rpcError) {
	switch method {
	case "write":
		var args struct {
			Data string `json:"data"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return nil, badArguments
		}
		if failure := c.writeInput(ctx, s, args.Data); failure != nil {
			return nil, failure
		}
		return fields{"bytes_written": len(args.Data)}, nil
	case "resize":
		var size terminalSize
		if json.Unmarshal(raw, &size) != nil || size.Columns == 0 || size.Rows == 0 ||
			size.Columns > 1000 || size.Rows > 1000 {
			return nil, badArguments
		}
		c.mu.Lock()
		c.sizes[s.ID] = size
		stream := c.streams[s.ID]
		c.mu.Unlock()
		if stream != nil {
			if err := stream.resize(ctx, size); err != nil {
				return nil, terminalUnavailable
			}
		}
		return fields{}, nil
	case "size":
		c.mu.Lock()
		size := c.terminalSizeLocked(s.ID)
		c.mu.Unlock()
		return fields{
			"columns": size.Columns, "rows": size.Rows,
			"cell_width_px": size.CellWidthPx, "cell_height_px": size.CellHeightPx,
			"owner": nil, "desired": []any{},
		}, nil
	case "title":
		return fields{"title": "Primary Terminal"}, nil
	case "pwd", "set_theme":
		return fields{}, nil
	case "input_mode":
		return fields{"echo": true, "canonical": true, "signals": true}, nil
	case "modes":
		return fields{"screen": "primary", "modes": []any{}}, nil
	case "process":
		return fields{"last_exit": nil}, nil
	case "program_status":
		return fields{"records": []any{}}, nil
	default:
		return nil, unknownMethod(method)
	}
}

func (c *control) writeInput(ctx context.Context, s session, input string) *rpcError {
	if input == "" {
		return nil
	}
	c.mu.Lock()
	stream := c.streams[s.ID]
	c.mu.Unlock()
	if stream != nil {
		if err := stream.write(frame.Input, []byte(input)); err != nil {
			return terminalUnavailable
		}
		return nil
	}
	// A standalone command such as rex send has a control connection but
	// doesn't subscribe to screen data. Use the same primary exec attach for
	// its raw input, then release it without requesting replay.
	conn, lease, err := c.server.openPrimary(ctx, c.projectID, s.sandboxID, false)
	if err != nil {
		slog.Debug("open Rex input", "sandbox", s.sandboxID, "error", err)
		return terminalUnavailable
	}
	defer lease.Release()
	defer func() { _ = conn.Close() }()
	writer := terminalStream{exec: conn}
	if err := writer.write(frame.Input, []byte(input)); err != nil {
		return terminalUnavailable
	}
	return nil
}

type terminalKey struct {
	Key    string `json:"key"`
	Mods   string `json:"mods"`
	Text   string `json:"text"`
	Action string `json:"action"`
}

func (key terminalKey) input() string {
	if key.Action == "release" {
		return ""
	}
	name := strings.TrimPrefix(key.Key, "key_")
	mods := strings.FieldsFunc(key.Mods, func(r rune) bool { return r == '+' || r == '|' || r == ',' || r == ' ' })
	ctrl, alt := false, false
	for _, mod := range mods {
		switch mod {
		case "ctrl", "control":
			ctrl = true
		case "alt", "option":
			alt = true
		}
	}
	var data string
	switch {
	case ctrl && len(name) == 1 && name[0] >= 'a' && name[0] <= 'z':
		data = string(rune(name[0] - 'a' + 1))
	case key.Text != "":
		data = key.Text
	default:
		switch name {
		case "enter", "return":
			data = "\r"
		case "backspace":
			data = "\x7f"
		case "tab":
			data = "\t"
		case "escape", "esc":
			data = "\x1b"
		case "space":
			data = " "
		case "arrow_up", "up":
			data = "\x1b[A"
		case "arrow_down", "down":
			data = "\x1b[B"
		case "arrow_right", "right":
			data = "\x1b[C"
		case "arrow_left", "left":
			data = "\x1b[D"
		case "home":
			data = "\x1b[H"
		case "end":
			data = "\x1b[F"
		case "delete":
			data = "\x1b[3~"
		default:
			if len(name) == 1 && name[0] >= 32 {
				data = name
			}
		}
	}
	if alt && data != "" {
		return "\x1b" + data
	}
	return data
}

func (c *control) terminalEvent(ctx context.Context, s session, args arguments) (any, *rpcError) {
	var input string
	switch args.Event.Type {
	case "key":
		var key terminalKey
		if json.Unmarshal(args.Event.Payload, &key) != nil {
			return nil, badArguments
		}
		input = key.input()
	case "paste":
		var paste struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(args.Event.Payload, &paste) != nil {
			return nil, badArguments
		}
		input = paste.Text
	case "focus", "mouse", "wheel":
		return fields{}, nil
	default:
		return nil, badArguments
	}
	if failure := c.writeInput(ctx, s, input); failure != nil {
		return nil, failure
	}
	return fields{}, nil
}
