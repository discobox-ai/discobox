package harnesscred

import (
	"encoding/json"
	"errors"
	"maps"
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
func (d Declaration) WithoutCredentialEntries(file File, drop func(env string) bool) (string, bool, error) {
	if !d.Credential(file.Path) {
		return file.Content, false, nil
	}
	tree, all, err := d.credentialEntries(file)
	if err != nil {
		return "", false, err
	}
	var entries [][]string
	for _, entry := range all {
		if slices.ContainsFunc(entry.Leaves, func(leaf CredentialLeaf) bool { return drop(leaf.Env) }) {
			entries = append(entries, entry.Path)
		}
	}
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
	for _, entry := range entries {
		tree = removeAt(tree, entry)
	}
	b, err := json.MarshalIndent(tree, "", "  ")
	if err != nil {
		return "", false, err
	}
	return string(b) + "\n", true, nil
}

// CredentialEntry is one login in a credential document: the subtree at Path,
// by the rule WithoutCredentialEntries removes, and the references in it.
type CredentialEntry struct {
	Path   []string
	Leaves []CredentialLeaf
}

// CredentialLeaf is a {"$secret": Env} reference at Path, from the
// document's root.
type CredentialLeaf struct {
	Path []string
	Env  string
}

// CredentialEntries is every entry of a credential document that references
// a variable, in document order, each with its references. A file that is not
// a declared credential document has none.
func (d Declaration) CredentialEntries(file File) ([]CredentialEntry, error) {
	if !d.Credential(file.Path) {
		return nil, nil
	}
	_, entries, err := d.credentialEntries(file)
	return entries, err
}

// credentialEntries is the decoded document and its entries.
func (d Declaration) credentialEntries(file File) (any, []CredentialEntry, error) {
	fields := d.fields(file.Path)
	var tree any
	if err := json.Unmarshal([]byte(file.Content), &tree); err != nil {
		return nil, nil, errors.New("invalid credential document")
	}
	var entries []CredentialEntry
	walk(tree, nil, func(path []string, value any) bool {
		name, ok := SecretReference(value)
		if !ok {
			return true
		}
		if len(path) == 0 {
			return false
		}
		at := credentialEntry(path, fields)
		n := slices.IndexFunc(entries, func(e CredentialEntry) bool { return slices.Equal(e.Path, at) })
		if n < 0 {
			entries = append(entries, CredentialEntry{Path: at})
			n = len(entries) - 1
		}
		entries[n].Leaves = append(entries[n].Leaves, CredentialLeaf{Path: path, Env: name})
		return false
	})
	return tree, entries, nil
}

// SecretValue is a leaf of a credential document its schema types as a
// secret kind, and what the leaf holds.
type SecretValue struct {
	Path  []string
	Value any
}

// SecretValues is every leaf of a credential document, as a sandbox has it on
// disk, that the document's schema types as a secret kind, whatever it holds:
// where a login sits, whether Discobox delivered it or not. A file that is
// not a declared credential document has none.
func (d Declaration) SecretValues(file File) ([]SecretValue, error) {
	if !d.Credential(file.Path) {
		return nil, nil
	}
	fields := d.fields(file.Path)
	var tree any
	if err := json.Unmarshal([]byte(file.Content), &tree); err != nil {
		return nil, errors.New("invalid credential document")
	}
	var values []SecretValue
	walk(tree, nil, func(path []string, value any) bool {
		if len(path) > 0 && secretLeaf(fields, path) {
			values = append(values, SecretValue{Path: path, Value: value})
			return false
		}
		return true
	})
	return values, nil
}

// walk visits every value of a decoded JSON document in document order,
// arrays by index and objects by sorted key, descending into a value only
// when visit says to.
func walk(value any, path []string, visit func(path []string, value any) bool) {
	if !visit(path, value) {
		return
	}
	switch v := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			walk(v[key], append(slices.Clone(path), key), visit)
		}
	case []any:
		for i, child := range v {
			walk(child, append(slices.Clone(path), strconv.Itoa(i)), visit)
		}
	}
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
