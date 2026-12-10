// Package programresume is OSC 7577, the Program Resume Protocol
// (https://www.superlogical.com/rex/docs/build/program-resume, revision 0.6),
// from the program's side: a program telling the terminal it runs in the
// command that brings it back after that terminal starts again, as
// programstatus is OSC 7501's.
//
// A report is `OSC 7577 ; body ST`, its body `key=value` pairs separated by
// `:` and ending with `mac`: the SHA-256, in lowercase hex, of the body
// before `:mac=`, then `:`, then the token the terminal gave the first
// process on it in TokenEnv. The token itself is never sent. A terminal with
// no token gave none, and is sent nothing.
package programresume

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// TokenEnv is the variable a terminal that takes reports sets in the
// environment of the first process on it. Its absence is a terminal that does
// not: a program reports nothing there.
const TokenEnv = "OSC7577_TOKEN" //nolint:gosec // the variable's name, not a credential.

// MaxSequence is the longest sequence, from `ESC ]` through ST, every
// terminal of the protocol parses: the spec's minimum. A longer one may be
// dropped, so Sequence makes none.
const MaxSequence = 2048

// Report is one report: the command that resumes the program, or a clear.
type Report struct {
	// PID is the process that owns the record: the program itself.
	PID int
	// Time is when the report is made. A terminal ignores one too far from
	// its own clock, so a report is made as it is sent.
	Time time.Time
	// Argv is the command, its first element a bare command name or an
	// absolute path. Each element is UTF-8 with no control character.
	Argv []string
	// Cwd is the absolute directory it runs in, or empty for none.
	Cwd string
	// Clear removes the owner's record instead.
	Clear bool
}

// MAC is the mac of a body, everything before `:mac=`, under token.
func MAC(body, token string) string {
	sum := sha256.Sum256([]byte(body + ":" + token))
	return hex.EncodeToString(sum[:])
}

// Sequence encodes r as a whole OSC 7577 sequence under token. It reports
// false when the sequence would be longer than MaxSequence.
func Sequence(token string, r Report) (string, bool) {
	body := "pid=" + strconv.Itoa(r.PID) + ":time=" + strconv.FormatInt(r.Time.Unix(), 10)
	if r.Clear {
		body += ":clear=1"
	} else {
		elements := make([]string, len(r.Argv))
		for i, arg := range r.Argv {
			elements[i] = base64.StdEncoding.EncodeToString([]byte(arg))
		}
		body += ":argv=" + strings.Join(elements, ",")
		if r.Cwd != "" {
			body += ":cwd=" + base64.StdEncoding.EncodeToString([]byte(r.Cwd))
		}
	}
	seq := "\x1b]7577;" + body + ":mac=" + MAC(body, token) + "\x1b\\"
	return seq, len(seq) <= MaxSequence
}
