// Package desknotify raises a notification on this machine's desktop: the
// freedesktop notification service on the session D-Bus (Linux),
// Notification Center through osascript (macOS). Windows has no backend yet,
// since a toast needs an application identity the installer does not register
// (ADR 26-12-02-939 §3); there, and wherever the desktop does not answer,
// Notify fails and the caller rings the terminal bell instead.
package desknotify

import (
	"context"
	"errors"
	"strings"
	"time"
)

// ErrUnsupported is a platform with no desktop notification backend: Windows.
var ErrUnsupported = errors.New("desktop notifications are not supported on this platform")

// appName is what the notification says it is from.
const appName = "discobox"

// timeout bounds one notification: a desktop that does not answer in this
// long is one the caller falls back from rather than waits on.
const timeout = 5 * time.Second

// Notify raises one notification with title and body. The text is shown as
// given; the caller has made it safe to show.
func Notify(ctx context.Context, title, body string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return notify(ctx, strings.TrimSpace(title), strings.TrimSpace(body))
}
