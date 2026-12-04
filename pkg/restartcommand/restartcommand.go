// Package restartcommand is OSC 7577: a program telling its terminal the
// command that restarts it, which Discobox types in place of the harness's
// relaunch command when the terminal is started again
// (ADR 26-12-04-219).
//
// A report is `OSC 7577 ; token=<token> : cmd=<base64> ST`: `key=value` pairs
// separated by `:`, as in OSC 7501. `cmd` is the base64 of the arguments
// joined by NUL bytes; a report with no `cmd`, or an empty one, clears the
// registration. `token` is the one the terminal gave the program it runs in
// its environment (TokenEnv): output a program only prints, such as a file it
// shows, cannot know it, so cannot register. Other keys are ignored, so the
// format can grow. A report that breaks a rule is ignored whole: it neither
// registers nor clears.
//
// It is the protocol and nothing of Discobox's: parsing a report and encoding
// one. The shim's screen emulator parses what the program in it writes, and
// the shim stores what it registers.
package restartcommand

import (
	"bytes"
	"encoding/base64"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Code is the OSC number the protocol is carried on.
const Code = 7577

// TokenEnv is the environment variable that carries, to the program a
// terminal runs, the token its reports must carry.
const TokenEnv = "DISCOBOX_RESTART_TOKEN"

// maxBody is the largest body a sequence of at most 4096 bytes, from `ESC ]`
// through a two-byte ST, can carry after its `7577;`, as for OSC 7501.
const maxBody = 4096 - len("\x1b]7577;") - len("\x1b\\")

// Report is one parsed OSC 7577 body: a command to register, or a clear when
// Command is empty, and the token it carried, which the receiver checks.
type Report struct {
	Token   string
	Command []string
}

// Clear reports whether r clears the registration.
func (r Report) Clear() bool { return len(r.Command) == 0 }

// Parse reads the data of an OSC 7577 sequence — `7577;` and the body, as an
// emulator hands an OSC handler, or the body alone — and reports false for one
// to ignore whole.
func Parse(data []byte) (Report, bool) {
	body := bytes.TrimPrefix(data, []byte("7577;"))
	if string(body) == "7577" {
		body = nil
	}
	if len(body) > maxBody {
		return Report{}, false
	}
	var encoded, token string
	for _, pair := range strings.Split(string(body), ":") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "cmd":
			encoded = strings.TrimSpace(value)
		case "token":
			token = strings.TrimSpace(value)
		}
	}
	if encoded == "" {
		return Report{Token: token}, true
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(encoded, "="))
	if err != nil {
		return Report{}, false
	}
	command := strings.Split(string(raw), "\x00")
	if command[0] == "" {
		return Report{}, false
	}
	for _, arg := range command {
		if !validArg(arg) {
			return Report{}, false
		}
	}
	return Report{Token: token, Command: command}, true
}

// validArg is UTF-8 with no control character: an argument is typed into a
// shell as part of one line, where a newline would end it.
func validArg(arg string) bool {
	if !utf8.ValidString(arg) {
		return false
	}
	for _, r := range arg {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// Sequence encodes command, carrying token, as a report, or as a clear when
// command is empty.
func Sequence(token string, command []string) string {
	body := "token=" + token
	if len(command) > 0 {
		body += ":cmd=" + base64.StdEncoding.EncodeToString([]byte(strings.Join(command, "\x00")))
	}
	return "\x1b]7577;" + body + "\x1b\\"
}
