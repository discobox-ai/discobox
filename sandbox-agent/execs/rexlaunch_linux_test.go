//go:build linux

package execs

import (
	"slices"
	"testing"
)

// A program started through rex-launch keeps the token it reports to rex with
// (OSC 7577), without which rex would ignore its reports.
func TestLauncherKeepsTheResumeToken(t *testing.T) {
	got := launcherBaseEnv([]string{
		"OSC7577_TOKEN=token", "TERM=xterm-256color", "PATH=/usr/bin",
		"REX_BLOCK=block", "LISTEN_FDS=1", "INVOCATION_ID=unit", "GODEBUG=", "SHLVL=1",
	})
	want := []string{"OSC7577_TOKEN=token", "TERM=xterm-256color", "PATH=/usr/bin"}
	if !slices.Equal(got, want) {
		t.Fatalf("launcher environment %q, want %q", got, want)
	}
}
