package rexterminal

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/rexproto"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

func unavailable() *rexproto.Error {
	return rexproto.Failure("conflict", "primary terminal is unavailable", http.StatusConflict)
}

func (s *Service) call(ctx context.Context, client string, call rexproto.Call) (any, *rexproto.Error) {
	switch call.Method {
	case "claim":
		return s.claimCall(client, call.Args)
	case "write":
		var args struct{ Data string }
		if json.Unmarshal(call.Args, &args) != nil {
			return nil, rexproto.InvalidArguments()
		}
		if err := s.sendInput(ctx, client, args.Data); err != nil {
			return nil, unavailable()
		}
		return fields{"bytes_written": len(args.Data)}, nil
	case "resize":
		var size terminalSize
		if json.Unmarshal(call.Args, &size) != nil || size.Columns == 0 || size.Rows == 0 ||
			size.Columns > 1000 || size.Rows > 1000 {
			return nil, rexproto.InvalidArguments()
		}
		if err := s.resize(ctx, client, size); err != nil {
			return nil, unavailable()
		}
		return fields{}, nil
	case "set_theme":
		var theme struct {
			Foreground string   `json:"foreground,omitempty"`
			Background string   `json:"background,omitempty"`
			Cursor     string   `json:"cursor,omitempty"`
			Palette    []string `json:"palette,omitempty"`
		}
		if json.Unmarshal(call.Args, &theme) != nil || len(theme.Palette) > 256 {
			return nil, rexproto.InvalidArguments()
		}
		if stream := s.lookup(client); stream != nil {
			stream.mu.Lock()
			err := stream.metadata(ctx, fields{
				"type": "theme", "foreground": theme.Foreground, "background": theme.Background,
				"cursor": theme.Cursor, "palette": theme.Palette,
			})
			stream.mu.Unlock()
			if err != nil {
				return nil, unavailable()
			}
		}
		return fields{}, nil
	case "event":
		return s.event(ctx, client, call.Args)
	default:
		return s.inspect(ctx, client, call)
	}
}

func (s *Service) withExec(ctx context.Context, client string, action func(net.Conn) error) error {
	if stream := s.lookup(client); stream != nil {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return action(stream.exec)
	}
	conn, _, release, err := s.attach(ctx, "false")
	if err != nil {
		return err
	}
	defer release()
	return action(conn)
}

func (s *Service) sendInput(ctx context.Context, client, data string) error {
	if data == "" {
		return nil
	}
	return s.withExec(ctx, client, func(conn net.Conn) error { return writeExec(conn, frame.Input, []byte(data)) })
}

func (s *Service) resize(ctx context.Context, client string, size terminalSize) error {
	if !s.ownsResize(client) {
		return nil
	}
	payload, err := json.Marshal(frame.ResizePayload{Cols: size.Columns, Rows: size.Rows, CellWidthPx: size.CellWidthPx, CellHeightPx: size.CellHeightPx})
	if err != nil {
		return err
	}
	return s.withExec(ctx, client, func(conn net.Conn) error { return writeExec(conn, frame.Resize, payload) })
}

func (s *Service) current(client string) (execs.Exec, bool) {
	if stream := s.lookup(client); stream != nil {
		return s.execs.Get(stream.execID)
	}
	return s.terminals.CurrentPrimary()
}

type terminalEvent struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

func (s *Service) event(ctx context.Context, client string, raw json.RawMessage) (any, *rexproto.Error) {
	var event terminalEvent
	if json.Unmarshal(raw, &event) != nil {
		return nil, rexproto.InvalidArguments()
	}
	var part shimruntime.InputPart
	switch event.Type {
	case "paste":
		if json.Unmarshal(event.Payload, &part) != nil {
			return nil, rexproto.InvalidArguments()
		}
	case "key":
		var key terminalKey
		if json.Unmarshal(event.Payload, &key) != nil {
			return nil, rexproto.InvalidArguments()
		}
		part.Key, part.Text = key.input()
		if part.Key == "" {
			return s.rawEvent(ctx, client, part.Text)
		}
	case "mouse", "wheel", "focus":
		return s.pointerEvent(ctx, client, event)
	default:
		return nil, rexproto.InvalidArguments()
	}
	if part.Text == "" && part.Key == "" {
		return fields{}, nil
	}
	exec, found := s.current(client)
	if !found || s.execs.Input(ctx, exec.ID, []shimruntime.InputPart{part}) != nil {
		return nil, unavailable()
	}
	return fields{}, nil
}

func (s *Service) rawEvent(ctx context.Context, client, data string) (any, *rexproto.Error) {
	if err := s.sendInput(ctx, client, data); err != nil {
		return nil, unavailable()
	}
	return fields{}, nil
}

type terminalKey struct {
	Key    string `json:"key"`
	Mods   string `json:"mods"`
	Text   string `json:"text"`
	Action string `json:"action"`
}

var namedKeys = map[string]string{
	"enter": "Enter", "return": "Enter", "backspace": "Backspace", "tab": "Tab",
	"escape": "Escape", "esc": "Escape", "space": "Space", "delete": "Delete",
	"arrow_up": "Up", "up": "Up", "arrow_down": "Down", "down": "Down",
	"arrow_right": "Right", "right": "Right", "arrow_left": "Left", "left": "Left",
	"home": "Home", "end": "End", "page_up": "PageUp", "page_down": "PageDown",
}

func (key terminalKey) input() (name, raw string) {
	if key.Action == "release" {
		return "", ""
	}
	name = strings.TrimPrefix(key.Key, "key_")
	mods := strings.FieldsFunc(key.Mods, func(r rune) bool { return r == '+' || r == '|' || r == ',' || r == ' ' })
	if (slices.Contains(mods, "ctrl") || slices.Contains(mods, "control")) && len(name) == 1 && name[0] >= 'a' && name[0] <= 'z' {
		if slices.Contains(mods, "alt") || slices.Contains(mods, "option") {
			return "", "\x1b" + string(rune(name[0]-'a'+1))
		}
		return "C-" + name, ""
	}
	if key.Text != "" {
		raw = key.Text
	} else if named := namedKeys[name]; named != "" {
		return named, ""
	} else if len(name) == 1 && name[0] >= 32 {
		raw = name
	}
	if raw != "" && (slices.Contains(mods, "alt") || slices.Contains(mods, "option")) {
		raw = "\x1b" + raw
	}
	return "", raw
}

func (s *Service) pointerEvent(ctx context.Context, client string, event terminalEvent) (any, *rexproto.Error) {
	var args struct {
		Action string
		Button string
		Mods   string
		X      int
		Y      int
		DeltaX float64 `json:"delta_x"`
		DeltaY float64 `json:"delta_y"`
	}
	if json.Unmarshal(event.Payload, &args) != nil {
		return nil, rexproto.InvalidArguments()
	}
	exec, found := s.current(client)
	if !found {
		return nil, unavailable()
	}
	screen, err := s.execs.Screen(ctx, exec.ID, 0)
	if err != nil {
		return nil, unavailable()
	}
	modes := screen.PrivateModes
	if event.Type == "focus" {
		if !modes[1004] {
			return fields{}, nil
		}
		switch args.Action {
		case "in":
			return s.rawEvent(ctx, client, "\x1b[I")
		case "out":
			return s.rawEvent(ctx, client, "\x1b[O")
		default:
			return nil, rexproto.InvalidArguments()
		}
	}
	if args.X < 0 || args.Y < 0 || args.X >= screen.Cols || args.Y >= screen.Rows {
		return fields{}, nil
	}
	tracking := modes[9] || modes[1000] || modes[1002] || modes[1003]
	var button ansi.MouseButton
	if event.Type == "wheel" {
		switch {
		case args.DeltaY > 0:
			button = ansi.MouseWheelUp
		case args.DeltaY < 0:
			button = ansi.MouseWheelDown
		case args.DeltaX > 0:
			button = ansi.MouseWheelLeft
		case args.DeltaX < 0:
			button = ansi.MouseWheelRight
		}
		if !tracking && screen.AltScreen && modes[1007] && (button == ansi.MouseWheelUp || button == ansi.MouseWheelDown) {
			key := "Up"
			if button == ansi.MouseWheelDown {
				key = "Down"
			}
			if err := s.execs.Input(ctx, exec.ID, []shimruntime.InputPart{{Key: key}}); err != nil {
				return nil, unavailable()
			}
			return fields{}, nil
		}
	} else {
		button = map[string]ansi.MouseButton{"left": ansi.MouseLeft, "middle": ansi.MouseMiddle, "right": ansi.MouseRight}[args.Button]
	}
	motion := args.Action == "move" || args.Action == "drag"
	release := args.Action == "release"
	if !tracking || (motion && !modes[1003] && (!modes[1002] || button == ansi.MouseNone)) ||
		(release && !modes[1000] && !modes[1002] && !modes[1003]) {
		return fields{}, nil
	}
	if release && !modes[1006] {
		button = ansi.MouseRelease
	}
	mods := strings.Split(args.Mods, "+")
	code := ansi.EncodeMouseButton(button, motion, slices.Contains(mods, "shift"), slices.Contains(mods, "alt"), slices.Contains(mods, "ctrl"))
	if modes[1006] {
		return s.rawEvent(ctx, client, ansi.MouseSgr(code, args.X, args.Y, release))
	}
	if args.X < 95 && args.Y < 95 {
		return s.rawEvent(ctx, client, ansi.MouseX10(code, args.X, args.Y))
	}
	return fields{}, nil
}
