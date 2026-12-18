// Package separateaccount refuses to start a local server for an elevated
// process that runs as another Windows account than the signed-in user.
//
// Discobox keeps a local server's state (its database, its peer identity, its
// pools and their images) in the profile of the account it runs as. Classic
// UAC elevation keeps the signed-in user's account and profile, so an elevated
// shell reaches the same server and state as a normal one. Windows
// Administrator protection does not: an elevated process runs as a separate,
// system-managed account (ADMIN_<user>) with a profile of its own. A server
// started there comes up on that profile's empty state, with a second pool and
// image download, and looks to its user like every box and secret is gone
// (discobox-ai/discobox#1535).
//
// A standard user who elevates under classic UAC by giving an administrator's
// credentials gets that administrator's account and profile too, and is
// refused the same way.
//
// The refusal keys on the account, not on elevation, so an administrator
// elevating under classic UAC is never refused. The CLI checks before it
// downloads or starts a server, and the server checks before it reads its
// configuration. AllowEnv is the override for someone who wants that
// account's own state.
package separateaccount

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// AllowEnv, set to a true value, lets an elevated process that runs as
// another account start a server on that account's own state.
const AllowEnv = "DISCOBOX_ALLOW_SEPARATE_ACCOUNT"

// identity is what the check compares: whether this process is elevated, the
// account it runs as, and the account signed in to its session. A SID is the
// account's identity, and a DOMAIN\name is compared only when the session
// user's SID could not be looked up.
type identity struct {
	elevated   bool
	processSID string
	// processName is "" when Windows could not name the process's SID.
	processName string
	// sessionName is "" when the session has no signed-in user, or it could
	// not be read: a service, a non-interactive logon. There is nothing to
	// compare with then, and the check allows the start.
	sessionName string
	// sessionSID is "" when sessionName could not be looked up: a domain
	// controller out of reach, an account Windows has no cached record of.
	sessionSID string
}

// Error is the refusal. It names both accounts and says how to go on.
type Error struct {
	// Process is the account this process runs as.
	Process string
	// Session is the account signed in to this process's session.
	Session string
}

func (e *Error) Error() string {
	return fmt.Sprintf("this process runs elevated as the Windows account %s, not as %s, the account signed in. "+
		"Windows elevates as another account under Administrator protection, or when a standard user gives an "+
		"administrator's credentials. Discobox keeps its boxes, secrets, and pools in the profile of the account it "+
		"runs as, so a server started here would come up on %s's separate, empty state. "+
		"Run discobox from a terminal that is not elevated, or set %s=1 to use %s's own state",
		e.Process, e.Session, e.Process, AllowEnv, e.Process)
}

// Check returns an *Error when this process is elevated, its session has a
// signed-in user, and that user is another account than the process's, unless
// AllowEnv allows it. The SIDs decide; the account names decide only when the
// session user's SID could not be looked up. Anywhere but Windows it returns
// nil.
func Check() error {
	if allowed(os.Getenv(AllowEnv)) {
		return nil
	}
	return check(current())
}

// check is the decision, apart from the Windows calls that gather its input.
func check(id identity) error {
	if !id.elevated || id.sessionName == "" {
		return nil
	}
	process := id.processName
	if process == "" {
		process = id.processSID
	}
	refusal := &Error{Process: process, Session: id.sessionName}
	switch {
	case id.processSID != "" && id.sessionSID != "":
		if strings.EqualFold(id.processSID, id.sessionSID) {
			return nil
		}
		return refusal
	case id.processName != "":
		// A session user whose SID could not be looked up still has a name,
		// and a name other than the process's is another account. Allowing
		// it would let a domain laptop off its network start the separate
		// state this package refuses.
		if strings.EqualFold(id.processName, id.sessionName) {
			return nil
		}
		return refusal
	default:
		return nil
	}
}

// allowed reports whether AllowEnv's value is a true one, as strconv reads it.
func allowed(value string) bool {
	ok, err := strconv.ParseBool(strings.TrimSpace(value))
	return err == nil && ok
}
