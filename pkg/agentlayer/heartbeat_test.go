package agentlayer

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// An agent heartbeats when its binary holds the heartbeat's text, wherever
// it falls, a read's end splitting it included; one that does not, and an
// empty one, does not.
func TestHeartbeatsFindsTheTextWhereverItFalls(t *testing.T) {
	padding := strings.Repeat("\x00binary", 20000)
	for name, tc := range map[string]struct {
		agent io.Reader
		want  bool
	}{
		"at the start":            {agent: strings.NewReader(ApplyHeartbeat + padding), want: true},
		"far in":                  {agent: strings.NewReader(padding + ApplyHeartbeat + padding), want: true},
		"split one byte per read": {agent: iotest.OneByteReader(strings.NewReader(padding[:200] + ApplyHeartbeat)), want: true},
		"split at the read's end": {agent: bytes.NewReader([]byte(strings.Repeat("x", 64<<10-5) + ApplyHeartbeat)), want: true},
		"an agent from before it": {agent: strings.NewReader(padding + "discobox-provision: heart"), want: false},
		"empty":                   {agent: strings.NewReader(""), want: false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Heartbeats(tc.agent)
			if err != nil || got != tc.want {
				t.Fatalf("Heartbeats = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	if _, err := Heartbeats(iotest.ErrReader(io.ErrUnexpectedEOF)); err == nil {
		t.Fatal("Heartbeats of an agent that cannot be read reported no error")
	}
}
