package harnesscapture

import (
	"encoding/json"
	"reflect"
	"testing"
)

// A declared route reads in the shape routes have now. One a bundle built
// before host patterns declares reads as it was meant, the host and every
// host beneath it and the path and below; one still declared with a use was
// judged, and with nothing to judge it reads as blocked, never as an open
// route (ADR 26-10-27-880 §8).
func TestADeclaredRouteReadsInTheShapeRoutesHaveNow(t *testing.T) {
	for _, tc := range []struct {
		declared string
		want     Route
	}{
		{`{"hosts":["githubcopilot.com"],"methods":["POST"],"paths":["/v1/**"]}`, Route{Hosts: []string{"githubcopilot.com"}, Methods: []string{"POST"}, Paths: []string{"/v1/**"}}},
		{`{"host":"githubcopilot.com"}`, Route{Hosts: []string{"*.githubcopilot.com", "githubcopilot.com"}}},
		{`{"host":"*"}`, Route{Hosts: []string{"*"}}},
	} {
		var got Route
		if err := json.Unmarshal([]byte(tc.declared), &got); err != nil {
			t.Fatalf("%s: %v", tc.declared, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s = %+v, want %+v", tc.declared, got, tc.want)
		}
	}
	// A legacy path holding * was literal, and would now be a glob.
	var refused Route
	if err := json.Unmarshal([]byte(`{"host":"github.com","path":"/a*b"}`), &refused); err == nil {
		t.Fatalf("a legacy route FromLegacy cannot say read as %+v", refused)
	}
}

func TestDeclaredRouteRejectsRetiredPolicy(t *testing.T) {
	for _, raw := range []string{
		`{"hosts":["api.example.com"],"blocked":false}`,
		`{"host":"api.example.com","blocked":true}`,
		`{"host":"api.example.com","use":"require approval"}`,
	} {
		var r Route
		if err := json.Unmarshal([]byte(raw), &r); err == nil {
			t.Errorf("accepted retired policy %s", raw)
		}
	}
}

func TestNumberedAccount(t *testing.T) {
	for _, tc := range []struct {
		env, base string
		want      bool
	}{
		{"TOKEN_2", "TOKEN", true},
		{"TOKEN_12", "TOKEN", true},
		{"TOKEN", "TOKEN", false},
		{"TOKEN_", "TOKEN", false},
		{"TOKEN_2X", "TOKEN", false},
		{"TOKEN_FILE", "TOKEN", false},
		{"token_2", "TOKEN", false},
		{"_2", "", false},
	} {
		if got := NumberedAccount(tc.env, tc.base); got != tc.want {
			t.Errorf("NumberedAccount(%q, %q) = %v, want %v", tc.env, tc.base, got, tc.want)
		}
	}
}
