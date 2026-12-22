package harnesscred

import (
	"slices"
	"strings"
)

// placeholders are the values Discobox's own sign-in writers put where a
// harness expects a token that Discobox obtains another way: a refresh the
// control plane makes, or a Copilot token the box exchanges.
var placeholders = []string{
	"discobox-refresh-happens-in-the-control-plane",
	"discobox-access-happens-in-the-control-plane",
	"discobox-copilot-token-is-exchanged-in-the-sandbox",
}

// Placeholder reports whether v is one of Discobox's own placeholder values,
// which a credential document may hold at a leaf typed placeholder or
// secret-or-placeholder. It is never a login.
func Placeholder(v any) bool {
	s, ok := v.(string)
	return ok && slices.Contains(placeholders, s)
}

// SecretReference recognizes a single, explicit credential binding. It never
// evaluates strings or reads arbitrary sandbox configuration.
func SecretReference(v any) (string, bool) {
	ref, ok := v.(map[string]any)
	if !ok || len(ref) != 1 {
		return "", false
	}
	name, ok := ref["$secret"].(string)
	return name, ok && envPattern.MatchString(name)
}

// credentialFieldMatch says whether a credential setting's field pattern
// matches path, segment by segment with `*` standing for any one segment,
// and where its first `*` is (-1 for none). Resolving a reference and the
// removal of a withheld credential's entries read a pattern through this one
// rule.
func credentialFieldMatch(pattern string, path []string) (star int, match bool) {
	segments := strings.Split(pattern, ".")
	if len(segments) != len(path) {
		return -1, false
	}
	star = -1
	for i := range segments {
		if segments[i] == "*" {
			if star < 0 {
				star = i
			}
			continue
		}
		if segments[i] != path[i] {
			return -1, false
		}
	}
	return star, true
}
