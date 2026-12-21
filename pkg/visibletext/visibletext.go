// Package visibletext says which text a person sees whole: text holding no
// character that a terminal acts on or that draws nothing. A person approves a
// secret's refresh command by reading it, so the server refuses hidden
// characters in one, and the clients show those already stored.
package visibletext

import (
	"unicode"
	"unicode/utf8"
)

// Hidden reports whether r does not show as itself: a control, a format
// character such as a bidirectional override, any space but U+0020, a
// variation selector, or another character Unicode says to draw as nothing,
// such as the Hangul filler. unicode.IsPrint alone accepts the last two.
func Hidden(r rune) bool {
	return !unicode.IsPrint(r) || unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// FirstHidden is the byte offset of the first hidden character of s, or -1
// when there is none. A byte that is not UTF-8 is hidden: a lone 0x9b starts a
// control sequence on an 8-bit terminal.
func FirstHidden(s string) int {
	for i, r := range s {
		if Hidden(r) {
			return i
		}
		if r == utf8.RuneError {
			if _, size := utf8.DecodeRuneInString(s[i:]); size == 1 {
				return i
			}
		}
	}
	return -1
}
