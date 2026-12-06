// Package rexconformance validates synthetic Rex wire examples without an adapter.
package rexconformance

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	referenceVersion = "1.0.2-preview.1"
	terminalCreator  = "com.superlogical.terminal"
	terminalWrite    = terminalCreator + ".write"
	shellFlavor      = terminalCreator + ".shell"
)

type wireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

type frame struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Seq     *uint64         `json:"seq"`
	Payload json.RawMessage `json:"payload"`
	Error   *wireError      `json:"error"`
}

type fixture struct {
	Source    string `json:"source"`
	Prototype string `json:"prototype"`
	Request   *frame `json:"request"`
	Response  *frame `json:"response"`
	Event     *frame `json:"event"`
}

func TestFixtures(t *testing.T) {
	cases := map[string]struct {
		method    string
		prototype string
		errorCode string
		status    int
		check     func(*testing.T, fixture)
	}{
		"help-all":               {method: "help.all", prototype: "reported_partial", check: checkHelp},
		"block-creator-list":     {method: "block_creator.list", prototype: "reported_partial", check: checkCreators},
		"session-list":           {method: "session.list", prototype: "reported_partial", check: checkSessions},
		"terminal-write":         {method: terminalWrite, prototype: "reported_implemented", check: checkWrite},
		"terminal-title-changed": {prototype: "unverified", check: checkTitleEvent},
		"invalid-terminal-write": {method: terminalWrite, prototype: "unverified", errorCode: "bad_request", status: 400, check: checkInvalidWrite},
		"unknown-method":         {method: "conformance.unknown", prototype: "unverified", errorCode: "method_not_found", status: 404},
		"local-only-method":      {method: "server.apple.privacy_status", prototype: "reported_missing", errorCode: "internal", status: 403},
		"unsupported-split":      {method: "session.new_split", prototype: "reported_missing", errorCode: "not_supported", status: 501, check: checkSplit},
	}

	paths, err := filepath.Glob(filepath.Join("testdata", referenceVersion, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != len(cases) {
		t.Errorf("found %d fixtures, want %d", len(paths), len(cases))
	}
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".json")
		t.Run(name, func(t *testing.T) {
			want, ok := cases[name]
			if !ok {
				t.Fatal("fixture has no validation case")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var test fixture
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&test); err != nil {
				t.Fatal(err)
			}
			if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
				t.Fatalf("unexpected data after fixture: %v", err)
			}
			source := "reference"
			if name == "unsupported-split" {
				source = "discobox_expectation"
			}
			if test.Source != source || test.Prototype != want.prototype {
				t.Fatalf("source=%q prototype=%q, want %q and %q", test.Source, test.Prototype, source, want.prototype)
			}
			if want.method == "" {
				event := test.Event
				if test.Request != nil || test.Response != nil || event == nil || event.Type != "event" ||
					event.ID != "" || event.Method != "" || event.Seq == nil || *event.Seq == 0 || event.Error != nil {
					t.Fatalf("invalid event envelope: %+v", event)
				}
			} else {
				request, response := test.Request, test.Response
				if test.Event != nil || request == nil || request.Type != "request" ||
					request.ID == "" || request.Method != want.method || request.Seq != nil || request.Error != nil {
					t.Fatalf("invalid request envelope for %s: %+v", want.method, request)
				}
				if response == nil || response.Type != "response" || response.ID != request.ID ||
					response.Method != "" || response.Seq == nil {
					t.Fatalf("invalid response envelope: %+v", response)
				}
				if want.errorCode == "" {
					if response.Error != nil || len(response.Payload) == 0 {
						t.Fatal("expected a response payload without an error")
					}
				} else if len(response.Payload) != 0 || response.Error == nil ||
					response.Error.Code != want.errorCode || response.Error.Status != want.status ||
					strings.TrimSpace(response.Error.Message) == "" {
					t.Fatalf("expected error %s (%d) without a payload, got %+v", want.errorCode, want.status, response)
				}
			}
			if want.check != nil {
				want.check(t, test)
			}
		})
	}
}

func decode(t *testing.T, payload json.RawMessage, dst any) {
	t.Helper()
	if err := json.Unmarshal(payload, dst); err != nil {
		t.Fatalf("invalid payload: %v", err)
	}
}

func checkHelp(t *testing.T, test fixture) {
	var result struct {
		Methods []struct {
			Name   string `json:"name"`
			Invoke struct {
				Method string `json:"method"`
			} `json:"invoke"`
			InputSchema  map[string]any `json:"input_schema"`
			OutputSchema map[string]any `json:"output_schema"`
		} `json:"methods"`
		BlockTypes []struct {
			Creator string   `json:"creator"`
			Flavors []string `json:"flavors"`
			Methods []struct {
				Name       string         `json:"name"`
				ArgsSchema map[string]any `json:"args_schema"`
			} `json:"methods"`
		} `json:"block_types"`
	}
	decode(t, test.Response.Payload, &result)
	if len(result.Methods) != 1 || result.Methods[0].Name != "session.list" ||
		result.Methods[0].Invoke.Method != "session.list" ||
		result.Methods[0].InputSchema["type"] != "object" || result.Methods[0].OutputSchema["type"] != "object" {
		t.Fatal("help fixture must describe session.list and its schemas")
	}
	if len(result.BlockTypes) != 1 || result.BlockTypes[0].Creator != terminalCreator {
		t.Fatal("help fixture must describe the terminal creator")
	}
	terminal := result.BlockTypes[0]
	if len(terminal.Flavors) != 1 || terminal.Flavors[0] != shellFlavor ||
		len(terminal.Methods) != 1 || terminal.Methods[0].Name != "write" ||
		terminal.Methods[0].ArgsSchema["type"] != "object" {
		t.Fatal("help fixture must describe the shell flavor and write arguments")
	}
}

func checkCreators(t *testing.T, test fixture) {
	var result struct {
		Creators []struct {
			Name    string `json:"name"`
			Flavors []struct {
				Flavor        string         `json:"flavor"`
				OptionsSchema map[string]any `json:"options_schema"`
			} `json:"flavors"`
			API struct {
				Methods map[string]map[string]any `json:"methods"`
				Events  map[string]map[string]any `json:"events"`
			} `json:"api"`
		} `json:"creators"`
	}
	decode(t, test.Response.Payload, &result)
	if len(result.Creators) != 1 || result.Creators[0].Name != terminalCreator {
		t.Fatal("creator list fixture must describe the terminal creator")
	}
	terminal := result.Creators[0]
	if len(terminal.Flavors) != 1 || terminal.Flavors[0].Flavor != shellFlavor ||
		terminal.Flavors[0].OptionsSchema["type"] != "object" ||
		terminal.API.Methods["write"]["input_schema"] == nil ||
		terminal.API.Methods["write"]["output_schema"] == nil ||
		terminal.API.Events["title_changed"]["type"] != "object" {
		t.Fatal("creator list fixture must describe shell options, write, and title_changed")
	}
}

func checkSessions(t *testing.T, test fixture) {
	var result struct {
		Sessions []struct {
			ID    string `json:"session_id"`
			Label string `json:"label"`
		} `json:"sessions"`
	}
	decode(t, test.Response.Payload, &result)
	if len(result.Sessions) != 1 || !strings.HasPrefix(result.Sessions[0].ID, "session:") ||
		result.Sessions[0].Label == "" {
		t.Fatal("session list fixture must include a labeled session")
	}
}

func writeArgs(t *testing.T, test fixture) *string {
	t.Helper()
	var request struct {
		SessionID string `json:"session_id"`
		BlockID   string `json:"block_id"`
		Args      *struct {
			Data *string `json:"data"`
		} `json:"args"`
	}
	decode(t, test.Request.Payload, &request)
	if !strings.HasPrefix(request.SessionID, "session:") ||
		!strings.HasPrefix(request.BlockID, "block:") || request.Args == nil {
		t.Fatal("terminal write must name a session and block and include args")
	}
	return request.Args.Data
}

func checkWrite(t *testing.T, test fixture) {
	data := writeArgs(t, test)
	var result struct {
		BytesWritten int `json:"bytes_written"`
	}
	decode(t, test.Response.Payload, &result)
	if data == nil || len(*data) <= len([]rune(*data)) || result.BytesWritten != len(*data) {
		t.Fatal("write fixture must demonstrate that bytes_written counts UTF-8 bytes")
	}
}

func checkInvalidWrite(t *testing.T, test fixture) {
	if writeArgs(t, test) != nil {
		t.Fatal("invalid write fixture must omit data")
	}
}

func checkSplit(t *testing.T, test fixture) {
	var request struct {
		SessionID string `json:"session_id"`
		Direction string `json:"direction"`
		Side      string `json:"side"`
		Layout    struct {
			Block struct {
				Flavor string `json:"flavor"`
			} `json:"block"`
		} `json:"layout"`
	}
	decode(t, test.Request.Payload, &request)
	if !strings.HasPrefix(request.SessionID, "session:") || request.Direction != "horizontal" ||
		request.Side != "after" || request.Layout.Block.Flavor != shellFlavor {
		t.Fatal("unsupported split fixture must contain a valid reference split request")
	}
}

func checkTitleEvent(t *testing.T, test fixture) {
	var event struct {
		Type    string `json:"type"`
		Payload struct {
			SessionID string `json:"session_id"`
			Event     struct {
				Type    string `json:"type"`
				Payload struct {
					BlockID string `json:"block_id"`
					Creator string `json:"creator_name"`
					Name    string `json:"name"`
					Payload struct {
						Title string `json:"title"`
						Owner struct {
							PID  int    `json:"pid"`
							Name string `json:"name"`
						} `json:"owner"`
					} `json:"payload"`
				} `json:"payload"`
			} `json:"event"`
		} `json:"payload"`
	}
	decode(t, test.Event.Payload, &event)
	block := event.Payload.Event
	if event.Type != "session_event" || !strings.HasPrefix(event.Payload.SessionID, "session:") ||
		block.Type != "block_event" || !strings.HasPrefix(block.Payload.BlockID, "block:") ||
		block.Payload.Creator != terminalCreator || block.Payload.Name != "title_changed" ||
		block.Payload.Payload.Title == "" || block.Payload.Payload.Owner.PID <= 0 ||
		block.Payload.Payload.Owner.Name == "" {
		t.Fatal("title change must be a terminal block event within a session")
	}
}
