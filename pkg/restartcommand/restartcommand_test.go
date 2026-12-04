package restartcommand

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"
)

func encode(args ...string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Join(args, "\x00")))
}

func TestParse(t *testing.T) {
	long := strings.Repeat("a", maxBody)
	for _, tc := range []struct {
		name  string
		data  string
		want  []string
		token string
		ok    bool
	}{
		{name: "argv", data: "7577;cmd=" + encode("claude", "--resume", "abc"), want: []string{"claude", "--resume", "abc"}, ok: true},
		{name: "body alone", data: "cmd=" + encode("sh"), want: []string{"sh"}, ok: true},
		{name: "unpadded", data: "7577;cmd=" + strings.TrimRight(encode("ab"), "="), want: []string{"ab"}, ok: true},
		{name: "empty argument kept", data: "7577;cmd=" + encode("printf", "", "x"), want: []string{"printf", "", "x"}, ok: true},
		{name: "unicode argument", data: "7577;cmd=" + encode("echo", "héllo wörld"), want: []string{"echo", "héllo wörld"}, ok: true},
		{name: "other keys ignored", data: "7577;cwd=" + encode("/tmp") + ":cmd=" + encode("ls"), want: []string{"ls"}, ok: true},
		{name: "token kept", data: "7577;token=abc:cmd=" + encode("ls"), want: []string{"ls"}, token: "abc", ok: true},
		{name: "a clear keeps its token", data: "7577;token=abc", token: "abc", ok: true},
		{name: "empty body clears", data: "7577;", ok: true},
		{name: "no body clears", data: "7577", ok: true},
		{name: "empty cmd clears", data: "7577;cmd=", ok: true},
		{name: "no cmd clears", data: "7577;future=1", ok: true},
		{name: "not base64", data: "7577;cmd=***", ok: false},
		{name: "newline in argument", data: "7577;cmd=" + encode("echo", "a\nrm -rf /"), ok: false},
		{name: "escape in argument", data: "7577;cmd=" + encode("echo", "\x1b[2J"), ok: false},
		{name: "C1 in argument", data: "7577;cmd=" + encode("echo", "\u009b"), ok: false},
		{name: "not UTF-8", data: "7577;cmd=" + encode("echo", "\xff"), ok: false},
		{name: "empty program", data: "7577;cmd=" + encode("", "x"), ok: false},
		{name: "too long", data: "7577;cmd=" + long, ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Parse([]byte(tc.data))
			if ok != tc.ok {
				t.Fatalf("Parse ok = %v, want %v", ok, tc.ok)
			}
			if !ok {
				return
			}
			if !reflect.DeepEqual(got.Command, tc.want) {
				t.Fatalf("Parse command = %q, want %q", got.Command, tc.want)
			}
			if got.Token != tc.token {
				t.Fatalf("Parse token = %q, want %q", got.Token, tc.token)
			}
			if got.Clear() != (len(tc.want) == 0) {
				t.Fatalf("Clear = %v for %q", got.Clear(), got.Command)
			}
		})
	}
}

func TestSequenceRoundTrips(t *testing.T) {
	command := []string{"discobox-harness-run", "--resume-session", "6a1f", ""}
	body := func(seq string) []byte { return []byte(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]"), "\x1b\\")) }
	got, ok := Parse(body(Sequence("t0k", command)))
	if !ok || !reflect.DeepEqual(got.Command, command) || got.Token != "t0k" {
		t.Fatalf("round trip = %+v, %v; want %q with its token", got, ok, command)
	}
	cleared, ok := Parse(body(Sequence("t0k", nil)))
	if !ok || !cleared.Clear() || cleared.Token != "t0k" {
		t.Fatalf("a clear parses as %+v, %v", cleared, ok)
	}
}
