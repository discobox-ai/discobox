package desknotify

import (
	"context"
	"fmt"
	"strings"

	"github.com/godbus/dbus/v5"
)

const (
	appName           = "discobox"
	notificationsName = "org.freedesktop.Notifications"
	notificationsPath = dbus.ObjectPath("/org/freedesktop/Notifications")
)

// notify calls org.freedesktop.Notifications.Notify on the session bus. A
// connection per notification: they are rare, and a long-lived one would need
// mending when the session's bus goes away under it.
func notify(ctx context.Context, title, body string) error {
	conn, err := dbus.ConnectSessionBus(dbus.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("connect to the session bus: %w", err)
	}
	defer conn.Close()
	var id uint32
	call := conn.Object(notificationsName, notificationsPath).CallWithContext(ctx,
		notificationsName+".Notify", 0,
		appName,                   // app_name
		uint32(0),                 // replaces_id
		"",                        // app_icon
		title,                     // summary
		markupEscape(body),        // body
		[]string{},                // actions
		map[string]dbus.Variant{}, // hints
		int32(-1),                 // expire_timeout: the server's default
	)
	if err := call.Store(&id); err != nil {
		return fmt.Errorf("raise a desktop notification: %w", err)
	}
	return nil
}

// markupEscape escapes what a notification server that takes body markup
// would read as markup. A server that does not take it shows the text with
// the entities as written, which the specification lets it do only for
// servers that announce no body-markup, and those are rare.
func markupEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
