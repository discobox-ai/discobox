//go:build linux

package rexconformance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// exampleValues are the fixtures' invented strings, which a server's answer
// matches by kind alone. Every other string in a fixture is one the server
// must send.
var exampleValues = []string{"title", "host_id", "session_id", "block_id", "label", "message", "owner.name"}

// covers reports how got lacks something want has: every member of an object,
// and for each element of an array some element that covers it.
func covers(path string, want, got any) error {
	switch want := want.(type) {
	case map[string]any:
		object, ok := got.(map[string]any)
		if !ok {
			return fmt.Errorf("%s is %T, want an object", path, got)
		}
		for key, value := range want {
			member, ok := object[key]
			if !ok {
				return fmt.Errorf("%s has no %q", path, key)
			}
			if err := covers(path+"."+key, value, member); err != nil {
				return err
			}
		}
	case []any:
		array, ok := got.([]any)
		if !ok {
			return fmt.Errorf("%s is %T, want an array", path, got)
		}
		for i, value := range want {
			var closest error
			if !slices.ContainsFunc(array, func(element any) bool {
				err := covers(path, value, element)
				// The deepest mismatch is the element that came closest.
				if err != nil && (closest == nil || len(err.Error()) > len(closest.Error())) {
					closest = err
				}
				return err == nil
			}) {
				return fmt.Errorf("%s has nothing like element %d: %w", path, i, closest)
			}
		}
	case string:
		text, ok := got.(string)
		if !ok {
			return fmt.Errorf("%s is %T, want a string", path, got)
		}
		example := slices.ContainsFunc(exampleValues, func(name string) bool { return strings.HasSuffix(path, "."+name) })
		if !example && text != want {
			return fmt.Errorf("%s is %q, want %q", path, text, want)
		}
	default:
		if fmt.Sprintf("%T", want) != fmt.Sprintf("%T", got) {
			return fmt.Errorf("%s is %T, want %T", path, got, want)
		}
	}
	return nil
}

func assertCovers(t *testing.T, want, got json.RawMessage) {
	t.Helper()
	var wanted, received any
	decode(t, want, &wanted)
	decode(t, got, &received)
	if err := covers("payload", wanted, received); err != nil {
		t.Error(err)
	}
}

// Each recorded fixture holds against the server: its request gets a response
// of the shape recorded, and its event arrives in that shape.
func TestLiveFixtures(t *testing.T) {
	s := startServer(t)
	box := newSession(t, openControl(t, s.socket), "box")
	block := box.script(t, "stty -echo; exec cat >/dev/null")

	paths, err := filepath.Glob(filepath.Join("testdata", referenceVersion, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".json")
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var test fixture
			decode(t, data, &test)
			if test.Event != nil {
				titled := box.script(t, `printf '\033]2;probe title\033\\'; exec sleep 600`)
				got := box.await(t, "title_changed", func(e event) bool { return e.BlockID == titled && e.Name == "title_changed" })
				var message frame
				decode(t, got.Frame, &message)
				assertCovers(t, test.Event.Payload, message.Payload)
				return
			}

			var payload any
			if len(test.Request.Payload) != 0 {
				object := map[string]any{}
				decode(t, test.Request.Payload, &object)
				if _, ok := object["session_id"]; ok {
					object["session_id"] = box.id
				}
				if _, ok := object["block_id"]; ok {
					object["block_id"] = block
				}
				payload = object
			}
			response := box.send(t, test.Request.Method, payload)
			want := test.Response
			// Nothing relies on what the server answers these two: a refusal
			// Discobox is to make itself, and a method recorded as refused
			// over TCP that the box's server, on a Unix socket, never uses.
			if test.Source == "discobox_expectation" || name == "local-only-method" {
				t.Logf("server's answer: error %+v", response.Error)
				return
			}
			if want.Error != nil {
				if response.Error == nil || response.Error.Code != want.Error.Code || response.Error.Status != want.Error.Status {
					t.Errorf("error = %+v, want %s (%d)", response.Error, want.Error.Code, want.Error.Status)
				}
				return
			}
			if response.Error != nil {
				t.Fatalf("error = %+v", response.Error)
			}
			assertCovers(t, want.Payload, response.Payload)
		})
	}
}
