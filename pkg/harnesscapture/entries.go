package harnesscapture

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// WithoutCredentialEntries is a credential document's content with every
// credential entry that references a variable drop matches left out, and
// whether any was (ADR 26-12-15-359 §2, §3). An entry is one login, so
// leaving out one field of it would leave a broken or mixed login: the
// subtree the document's field pattern for the reference names as one
// element, up to its first `*` (one of omp's credentials, one provider's
// object in pi's auth.json), else the reference's top-level key (Codex's
// tokens, Claude Code's claudeAiOauth or a lone primaryApiKey). Every other
// field is kept. A file that is not a registered credential document is
// returned as it is.
func (d Definition) WithoutCredentialEntries(file File, drop func(env string) bool) (string, bool, error) {
	if !slices.Contains(d.CredentialFiles, file.Path) {
		return file.Content, false, nil
	}
	var fields map[string]string
	for _, setting := range d.CredentialSettings {
		if setting.Path == file.Path {
			fields = setting.Fields
		}
	}
	var tree any
	if err := json.Unmarshal([]byte(file.Content), &tree); err != nil {
		return "", false, errors.New("invalid credential document")
	}
	var entries [][]string
	var visit func(value any, path []string)
	visit = func(value any, path []string) {
		if name, ok := SecretReference(value); ok {
			if drop(name) && len(path) > 0 {
				entries = append(entries, credentialEntry(path, fields))
			}
			return
		}
		switch v := value.(type) {
		case map[string]any:
			for key, child := range v {
				visit(child, append(slices.Clone(path), key))
			}
		case []any:
			for i, child := range v {
				visit(child, append(slices.Clone(path), strconv.Itoa(i)))
			}
		}
	}
	visit(tree, nil)
	if len(entries) == 0 {
		return file.Content, false, nil
	}
	// Removed deepest and last first, so an array's later elements go before
	// the earlier ones whose removal would shift their indices.
	slices.SortFunc(entries, func(a, b []string) int {
		for i := 0; i < len(a) && i < len(b); i++ {
			if a[i] == b[i] {
				continue
			}
			ai, aErr := strconv.Atoi(a[i])
			bi, bErr := strconv.Atoi(b[i])
			if aErr == nil && bErr == nil {
				return bi - ai
			}
			return strings.Compare(b[i], a[i])
		}
		return len(b) - len(a)
	})
	entries = slices.CompactFunc(entries, slices.Equal)
	for _, entry := range entries {
		tree = removeAt(tree, entry)
	}
	b, err := json.MarshalIndent(tree, "", "  ")
	if err != nil {
		return "", false, err
	}
	return string(b) + "\n", true, nil
}

// credentialEntry is the path of the entry holding the reference at path:
// up to the first `*` segment of the field pattern that matches it, else its
// first segment. Were two patterns with a `*` to match, the shorter entry
// wins, so no part of a login is left behind.
func credentialEntry(path []string, fields map[string]string) []string {
	end := 0
	for pattern := range fields {
		if star, match := credentialFieldMatch(pattern, path); match && star >= 0 && (end == 0 || star+1 < end) {
			end = star + 1
		}
	}
	return slices.Clone(path[:max(end, 1)])
}

// removeAt is tree without the value at path.
func removeAt(tree any, path []string) any {
	if len(path) == 0 {
		return tree
	}
	switch v := tree.(type) {
	case map[string]any:
		if len(path) == 1 {
			delete(v, path[0])
			return v
		}
		if child, ok := v[path[0]]; ok {
			v[path[0]] = removeAt(child, path[1:])
		}
		return v
	case []any:
		i, err := strconv.Atoi(path[0])
		if err != nil || i < 0 || i >= len(v) {
			return v
		}
		if len(path) == 1 {
			return slices.Delete(v, i, i+1)
		}
		v[i] = removeAt(v[i], path[1:])
		return v
	}
	return tree
}
