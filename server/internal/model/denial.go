package model

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxDenialMessageBytes bounds the message a denial carries to the box that
// asked (ADR 26-12-04-993 §2).
const MaxDenialMessageBytes = 4096

// DenialMessage checks a denial's message and returns it as it is stored:
// trimmed, and empty when it was blank. It is plain text: a message over
// MaxDenialMessageBytes, not valid UTF-8, or with a control character other
// than newline and tab is refused, never stripped, so the person learns that
// it would not have reached the box as they typed it.
func DenialMessage(raw string) (string, error) {
	message := strings.TrimSpace(raw)
	if len(message) > MaxDenialMessageBytes {
		return "", fmt.Errorf("a denial's message is at most %d bytes", MaxDenialMessageBytes)
	}
	if !utf8.ValidString(message) {
		return "", errors.New("a denial's message must be UTF-8 text")
	}
	for _, r := range message {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return "", errors.New("a denial's message is plain text: no control characters but newline and tab")
		}
	}
	return message, nil
}
