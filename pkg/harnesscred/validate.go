package harnesscred

import "strings"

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
