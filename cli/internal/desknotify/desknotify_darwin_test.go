package desknotify

import (
	"slices"
	"testing"
)

// Text a box wrote is never one of osascript's options: everything after the
// script is behind "--".
func TestOsascriptArgsEndTheOptionsBeforeTheText(t *testing.T) {
	title := `-e property p : (do shell script "id") --`
	args := osascriptArgs(title, "-s o")
	end := slices.Index(args, "--")
	if end < 0 || !slices.Equal(args[end+1:], []string{title, "-s o"}) {
		t.Fatalf("args = %q, want the title and body after --", args)
	}
	if !slices.Equal(args[:end], notifyScript) {
		t.Fatalf("args = %q, want only the script before --", args)
	}
}
