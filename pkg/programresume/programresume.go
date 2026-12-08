// Package programresume is OSC 7577, the Program Resume Protocol
// (https://www.superlogical.com/rex/docs/build/program-resume, revision 0.6):
// a program telling its terminal the command that resumes it after the
// terminal starts again. It is the protocol and nothing of Discobox's —
// checking a report a program wrote, and encoding one — as programstatus is
// OSC 7501's; the shim decides what a report it accepts does (ADR
// 26-12-04-219).
//
// A report is `OSC 7577 ; body ST`, its body `key=value` pairs separated by
// `:` and ending with `mac`, a SHA-256 over the body before `:mac=`, then
// `:`, then the token the terminal gave its first process in TokenEnv. The
// token itself is never sent, so a report a terminal only shows — a file
// printed with cat, a page fetched with curl — cannot be made by whoever wrote
// it, and the token never lands in what the terminal records.
package programresume

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Code is the OSC number the protocol is carried on.
const Code = 7577

// TokenEnv is the variable a terminal sets in the environment of the first
// process on each pseudo-terminal, and whose presence says it takes reports.
const TokenEnv = "OSC7577_TOKEN" //nolint:gosec // the variable's name, not a credential.

// Window is how far a report's time may be from the terminal's clock, either
// way, the spec's suggested 60 seconds.
const Window = 60 * time.Second

// MaxSequence is the longest sequence this terminal parses, from `ESC ]`
// through a two-byte ST: the spec's minimum is 2048, and longer ones are
// accepted.
const MaxSequence = 4096

// maxBody is the longest body a MaxSequence-byte sequence carries.
const maxBody = MaxSequence - len("\x1b]7577;") - len("\x1b\\")

// MaxArgs is the most argv elements a report may carry: the spec's minimum is
// 64.
const MaxArgs = 256

// implemented is every key this terminal implements, for `need`.
var implemented = map[string]bool{"pid": true, "time": true, "argv": true, "cwd": true, "clear": true, "need": true, "mac": true}

// Report is one checked OSC 7577 report: a command to resume, or a clear.
type Report struct {
	// PID is the owning process, which may not be the one that sent it.
	PID int
	// Time is when the program made the report.
	Time time.Time
	// Argv is the command, its first element a bare command name or an
	// absolute path; empty for a clear.
	Argv []string
	// Cwd is the absolute directory it runs in, or empty.
	Cwd string
	// Clear removes the owner's record.
	Clear bool
}

// Verdict is what a terminal does with a report.
type Verdict int

const (
	// Ignored has no effect: a report cut short, too long, not ending with
	// a valid mac, or with a time outside the window. Nothing in it is
	// trusted, not even its pid.
	Ignored Verdict = iota
	// Rejected came with a valid mac and time but breaks a rule; the
	// terminal removes every record of its owner, Report.PID when it was
	// read.
	Rejected
	// Accepted is a report to act on.
	Accepted
)

// Check verifies and decodes an OSC 7577 sequence's data — `7577;` and the
// body, as an emulator hands an OSC handler, or the body alone — against
// token at now. The mac and the time are checked before any other key is
// decoded. The error says why a report was ignored or rejected.
func Check(data []byte, token string, now time.Time) (Report, Verdict, error) {
	body := bytes.TrimPrefix(data, []byte("7577;"))
	if len(body) > maxBody {
		return Report{}, Ignored, errors.New("longer than this terminal parses")
	}
	if token == "" {
		return Report{}, Ignored, errors.New("no token")
	}
	at := bytes.LastIndex(body, []byte(":mac="))
	if at < 0 {
		return Report{}, Ignored, errors.New("does not end with mac")
	}
	mac := body[at+len(":mac="):]
	if len(mac) != sha256.Size*2 || !lowerHex(mac) {
		return Report{}, Ignored, errors.New("does not end with mac")
	}
	want := MAC(string(body[:at]), token)
	if subtle.ConstantTimeCompare(mac, []byte(want)) != 1 {
		return Report{}, Ignored, errors.New("mac does not match")
	}
	pairs, malformed := split(string(body[:at]))
	when, ok := pairs["time"]
	if !ok {
		return Report{}, Ignored, errors.New("no time")
	}
	seconds, err := positive(when)
	if err != nil || seconds > math.MaxInt64/int64(time.Second) {
		return Report{}, Ignored, errors.New("time cannot be read")
	}
	reported := time.Unix(seconds, 0)
	if diff := now.Sub(reported); diff > Window || diff < -Window {
		return Report{}, Ignored, fmt.Errorf("time is %s from this terminal's clock", diff.Round(time.Second))
	}
	report := Report{Time: reported}
	pid, ok := pairs["pid"]
	if malformed != nil {
		// Malformed past a valid mac and time: the whole report is rejected,
		// for its owner when one can still be read.
		if owner, err := positive(pid); ok && err == nil && owner <= math.MaxInt32 {
			report.PID = int(owner)
		}
		return report, Rejected, malformed
	}
	if !ok {
		return report, Rejected, errors.New("no pid")
	}
	owner, err := positive(pid)
	if err != nil || owner > math.MaxInt32 {
		return report, Rejected, errors.New("pid cannot be read")
	}
	report.PID = int(owner)
	if need, ok := pairs["need"]; ok {
		for _, key := range strings.Split(need, ",") {
			if !implemented[key] {
				return report, Rejected, fmt.Errorf("needs %q, which this terminal does not implement", key)
			}
		}
	}
	argv, hasArgv := pairs["argv"]
	cleared, hasClear := pairs["clear"]
	switch {
	case hasArgv == hasClear:
		return report, Rejected, errors.New("not exactly one of argv and clear")
	case hasClear:
		if cleared != "1" {
			return report, Rejected, errors.New("clear is not 1")
		}
		report.Clear = true
		return report, Accepted, nil
	}
	elements := strings.Split(argv, ",")
	if len(elements) > MaxArgs {
		return report, Rejected, fmt.Errorf("more than %d arguments", MaxArgs)
	}
	for i, element := range elements {
		arg, err := decode(element)
		if err != nil {
			return report, Rejected, fmt.Errorf("argument %d: %w", i, err)
		}
		report.Argv = append(report.Argv, arg)
	}
	switch first := report.Argv[0]; {
	case first == "":
		return report, Rejected, errors.New("the command is empty")
	case strings.HasPrefix(first, "-"):
		return report, Rejected, errors.New("the command starts with -")
	case strings.Contains(first, "/") && !strings.HasPrefix(first, "/"):
		return report, Rejected, errors.New("the command is a relative path")
	}
	if encoded, ok := pairs["cwd"]; ok {
		cwd, err := decode(encoded)
		if err != nil {
			return report, Rejected, fmt.Errorf("cwd: %w", err)
		}
		if !strings.HasPrefix(cwd, "/") {
			return report, Rejected, errors.New("cwd is not an absolute path")
		}
		report.Cwd = cwd
	}
	return report, Accepted, nil
}

// split reads a body's pairs. Every pair needs a key of [a-z]+ and a value
// of the spec's characters, and no key repeats; a key this package does not
// know is kept, and ignored by Check unless `need` names it. A body that
// breaks a rule still returns the well-formed pairs that appear once, which
// is where a rejected report's owner is read from.
func split(body string) (map[string]string, error) {
	pairs := map[string]string{}
	repeated := map[string]bool{}
	var malformed error
	for _, pair := range strings.Split(body, ":") {
		key, value, ok := strings.Cut(pair, "=")
		if err := checkPair(key, value, ok); err != nil {
			if malformed == nil {
				malformed = err
			}
			continue
		}
		if _, ok := pairs[key]; ok || repeated[key] {
			if malformed == nil {
				malformed = fmt.Errorf("key %s repeats", key)
			}
			repeated[key] = true
			delete(pairs, key)
			continue
		}
		pairs[key] = value
	}
	return pairs, malformed
}

func checkPair(key, value string, ok bool) error {
	if !ok || key == "" {
		return fmt.Errorf("malformed pair %q", key+"="+value)
	}
	for _, r := range key {
		if r < 'a' || r > 'z' {
			return fmt.Errorf("malformed key %q", key)
		}
	}
	for _, r := range value {
		if !valueRune(r) {
			return fmt.Errorf("value of %s has %q", key, r)
		}
	}
	return nil
}

func valueRune(r rune) bool {
	switch {
	case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return true
	}
	return strings.ContainsRune("_.,+/=-", r)
}

func lowerHex(b []byte) bool {
	for _, c := range b {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// positive reads [1-9][0-9]*.
func positive(s string) (int64, error) {
	if s == "" || s[0] == '0' {
		return 0, errors.New("not a positive number")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not a positive number")
		}
	}
	return strconv.ParseInt(s, 10, 64)
}

// decode reads one standard base64 element, padding optional, of UTF-8 text
// with no control character.
func decode(element string) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(element, "="))
	if err != nil {
		return "", errors.New("not base64")
	}
	text := string(raw)
	if !utf8.ValidString(text) {
		return "", errors.New("not UTF-8")
	}
	for _, r := range text {
		if unicode.IsControl(r) {
			return "", errors.New("has a control character")
		}
	}
	return text, nil
}

// MAC is the mac of a body, everything before `:mac=`, under token.
func MAC(body, token string) string {
	sum := sha256.Sum256([]byte(body + ":" + token))
	return hex.EncodeToString(sum[:])
}

// Sequence encodes r as a whole OSC 7577 sequence under token.
func Sequence(token string, r Report) string {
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
	return "\x1b]7577;" + body + ":mac=" + MAC(body, token) + "\x1b\\"
}
