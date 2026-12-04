package model

import (
	"strings"
	"testing"
)

func TestDenialMessage(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
		refused         bool
	}{
		{name: "blank is none", raw: "  \n\t ", want: ""},
		{name: "trimmed", raw: "  ask for read-only on discobox-ai/vm\n", want: "ask for read-only on discobox-ai/vm"},
		{name: "newline and tab kept", raw: "too wide:\n\task for one repo", want: "too wide:\n\task for one repo"},
		{name: "at the limit", raw: strings.Repeat("a", MaxDenialMessageBytes), want: strings.Repeat("a", MaxDenialMessageBytes)},
		{name: "over the limit", raw: strings.Repeat("a", MaxDenialMessageBytes+1), refused: true},
		{name: "escape sequence", raw: "no \x1b[31mred", refused: true},
		{name: "carriage return", raw: "a\rb", refused: true},
		{name: "C1 control", raw: "a\u0085b", refused: true},
		{name: "invalid UTF-8", raw: "a\xffb", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DenialMessage(tc.raw)
			if tc.refused {
				if err == nil {
					t.Fatalf("DenialMessage(%q) = %q, want refused", tc.raw, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("DenialMessage(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
			}
		})
	}
}
