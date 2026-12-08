package desknotify

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// notifyScript shows its two arguments as a notification. They are passed as
// arguments rather than spliced into the script, so nothing in them is read
// as AppleScript, and after "--", so a title a box wrote that starts with "-"
// is not read as one of osascript's own options (-e would run it as a
// statement).
var notifyScript = []string{
	"-e", "on run argv",
	"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
	"-e", "end run",
}

// notify asks Notification Center through osascript, which every macOS has.
func notify(ctx context.Context, title, body string) error {
	args := osascriptArgs(title, body)
	out, err := exec.CommandContext(ctx, "osascript", args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("raise a notification: %w: %s", err, msg)
		}
		return fmt.Errorf("raise a notification: %w", err)
	}
	return nil
}

// osascriptArgs is osascript's command line for one notification.
func osascriptArgs(title, body string) []string {
	return append(append(append([]string{}, notifyScript...), "--"), title, body)
}
