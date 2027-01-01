// Package termsafe writes outside text so that a terminal shows it instead of
// acting on it.
package termsafe

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/visibletext"
)

// Escape writes every rune of value that is neither printable nor one keep
// lets through as its Go escape: C0 and C1 controls, including ESC, and
// invisible format characters such as bidirectional overrides. A nil keep lets
// nothing through.
//
// A variation selector passes, since an emoji in ordinary text holds one. Text
// a person approves by reading goes through EscapeHidden.
func Escape(value string, keep func(rune) bool) string {
	return escape(value, func(r rune) bool { return !unicode.IsPrint(r) && (keep == nil || !keep(r)) })
}

// EscapeHidden writes every character that does not show as itself
// (visibletext.Hidden) as its Go escape, for a command a person reads before
// running it and for a secret's sentinel format.
func EscapeHidden(value string) string {
	return escape(value, visibletext.Hidden)
}

func escape(value string, hidden func(rune) bool) string {
	var b strings.Builder
	for i := 0; i < len(value); {
		r, size := utf8.DecodeRuneInString(value[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, value[i])
		case !hidden(r):
			b.WriteRune(r)
		case !unicode.IsPrint(r):
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		// strconv quotes only what IsPrint refuses.
		case r > 0xFFFF:
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
		i += size
	}
	return b.String()
}
