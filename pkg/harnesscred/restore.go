package harnesscred

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Restore is one credential document to put back as a box is delivered it
// (ADR 26-12-23-117 §1).
type Restore struct {
	// Path is the declared credential document, and Existing what the box
	// holds there.
	Path     string
	Existing string
	// Delivered is what is installed of the document now, its references
	// resolved (InstallableCredential), and Entries the logins in it. Both
	// are empty when the document delivers nothing.
	Delivered string
	Entries   []CredentialEntry
	// Written is the document as the harness is given it, whatever of it is
	// delivered now: its literal values are what a login no longer delivered
	// was written with.
	Written string
	// LoggedIn reports whether the box is delivered a login by any of the
	// harness's documents, which is when the Competing fields go.
	LoggedIn bool
	// Stale reports whether a value is a sentinel the box was delivered
	// earlier and no longer has.
	Stale func(value string) bool
	// Current reports whether a value is a sentinel the box is delivered now.
	Current func(value string) bool
	// Install also writes the delivered document's other literal fields, as
	// an install at terminal create and revive does.
	Install bool
}

// RestoreAction is what to do with the file.
type RestoreAction int

const (
	// RestoreKeep leaves the file as it is.
	RestoreKeep RestoreAction = iota
	// RestoreWrite replaces it with the returned content.
	RestoreWrite
	// RestoreRemove deletes it: nothing but what Discobox wrote is left.
	RestoreRemove
)

// Restore is the document a box should hold in place of r.Existing. A file
// that is not a declared and typed credential document, or is no longer JSON,
// is kept: nothing in it tells what Discobox wrote.
//
// Each delivered login whose values are not all as delivered is written back
// whole, with the other typed values the document sets. A login that is an
// element of a list is written with its whole list, so a list that got shorter
// keeps no second copy of one. Fields the CLI would use instead are removed,
// unless they hold only current sentinels, which something else Discobox
// delivers wrote. A login no longer delivered that still holds only earlier
// sentinels is removed. Everything else in the file stays.
func (d Declaration) Restore(r Restore) (string, RestoreAction) {
	if !d.Credential(r.Path) || !d.Typed(r.Path) {
		return "", RestoreKeep
	}
	tree, ok := decodeJSON(r.Existing)
	if !ok {
		return "", RestoreKeep
	}
	var want any
	if r.Delivered != "" {
		if want, ok = decodeJSON(r.Delivered); !ok {
			return "", RestoreKeep
		}
	}
	setting := d.setting(r.Path)
	changed := false
	put := func(path []string) bool {
		value, found := lookup(want, path)
		if !found {
			return true
		}
		if have, ok := lookup(tree, path); ok && matches(have, value, path, setting.Derived) {
			return true
		}
		next, fits := set(tree, path, value)
		if !fits {
			return false
		}
		tree, changed = next, true
		return true
	}

	fits := true
	for _, entry := range r.Entries {
		fits = put(listOrEntry(want, entry.Path)) && fits
	}
	wantObject, _ := want.(map[string]any)
	if len(r.Entries) > 0 {
		walk(want, nil, func(path []string, _ any) bool {
			if within(path, r.Entries) {
				return false
			}
			if len(path) > 0 && typedLeaf(setting.Fields, path) {
				fits = put(path) && fits
				return false
			}
			return true
		})
	}
	if r.Install {
		for _, key := range slices.Sorted(maps.Keys(wantObject)) {
			if !slices.ContainsFunc(r.Entries, func(e CredentialEntry) bool { return e.Path[0] == key }) {
				fits = put([]string{key}) && fits
			}
		}
	}
	if !fits {
		// The file's shape is not the document's: it is written as
		// delivered.
		return r.Delivered, RestoreWrite
	}

	object, isObject := tree.(map[string]any)
	if r.LoggedIn && isObject {
		for _, field := range setting.Competing {
			if _, delivered := wantObject[field]; delivered {
				put([]string{field})
			} else if value, found := object[field]; found && value != nil && !delivers(value, field, r.Current, setting) {
				delete(object, field)
				changed = true
			}
		}
	}

	stale := d.staleEntries(tree, r, setting)
	for _, path := range stale {
		tree = removeAt(tree, path)
		changed = true
	}
	if len(stale) > 0 && len(r.Entries) == 0 {
		if object, isObject := tree.(map[string]any); isObject {
			if onlyWritten(object, setting) {
				return "", RestoreRemove
			}
			dropWritten(object, r.Written, setting)
		}
	}

	if !changed {
		return "", RestoreKeep
	}
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(tree); err != nil {
		return "", RestoreKeep
	}
	return b.String(), RestoreWrite
}

// staleEntries are the logins of tree that are no longer delivered and hold
// nothing but what Discobox wrote: at least one earlier sentinel, and in
// every other secret leaf another, a placeholder or nothing. They are in the
// order to remove them.
func (d Declaration) staleEntries(tree any, r Restore, setting Setting) [][]string {
	if r.Stale == nil {
		return nil
	}
	type state struct {
		path        []string
		stale, held bool
	}
	found := map[string]*state{}
	walk(tree, nil, func(path []string, value any) bool {
		if len(path) == 0 || !secretLeaf(setting.Fields, path) {
			return true
		}
		// What the CLI derives from a login says nothing about whose it is.
		if derivedLeaf(setting.Derived, path) {
			return false
		}
		entry := credentialEntry(path, setting.Fields)
		if slices.ContainsFunc(r.Entries, func(e CredentialEntry) bool { return slices.Equal(e.Path, entry) }) {
			return false
		}
		key := strings.Join(entry, "\x00")
		if found[key] == nil {
			found[key] = &state{path: entry}
		}
		text, isString := value.(string)
		switch {
		case noSecret(value):
		case isString && r.Stale(text):
			found[key].stale = true
		default:
			found[key].held = true
		}
		return false
	})
	var paths [][]string
	for _, s := range found {
		if s.stale && !s.held {
			paths = append(paths, s.path)
		}
	}
	sortForRemoval(paths)
	return paths
}

// listOrEntry is the path to write for the entry at path: the outermost list
// of the delivered document that holds it, or path itself. An element is
// found by its index alone, which names another login once one before it is
// gone.
func listOrEntry(want any, path []string) []string {
	for n := range path {
		if value, found := lookup(want, path[:n]); found {
			if _, isList := value.([]any); isList {
				return path[:n]
			}
		}
	}
	return path
}

// noSecret reports whether what a secret leaf holds is no credential.
func noSecret(value any) bool {
	return value == nil || value == "" || Placeholder(value)
}

// delivers reports whether every secret under the field holds a current
// sentinel, and there is at least one.
func delivers(value any, field string, current func(string) bool, setting Setting) bool {
	if current == nil {
		return false
	}
	found, other := false, false
	walk(value, []string{field}, func(path []string, leaf any) bool {
		if !secretLeaf(setting.Fields, path) {
			return true
		}
		text, isString := leaf.(string)
		switch {
		case noSecret(leaf):
		case isString && current(text):
			found = true
		default:
			other = true
		}
		return false
	})
	return found && !other
}

// onlyWritten reports whether nothing but fields Discobox writes is left of a
// document whose last login was just removed, and no secret is still held in
// any of them, however deep.
func onlyWritten(object map[string]any, setting Setting) bool {
	for key, value := range object {
		if slices.Contains(setting.Competing, key) {
			continue
		}
		if _, typed := setting.Fields[key]; typed {
			continue
		}
		if list, isList := value.([]any); !isList || len(list) > 0 {
			return false
		}
	}
	held := false
	walk(object, nil, func(path []string, value any) bool {
		if len(path) == 0 || !secretLeaf(setting.Fields, path) {
			return true
		}
		held = held || !noSecret(value)
		return false
	})
	return !held
}

// dropWritten removes the typed top-level values that still hold what the
// document was written with.
func dropWritten(object map[string]any, written string, setting Setting) {
	tree, _ := decodeJSON(written)
	wrote, ok := tree.(map[string]any)
	if !ok {
		return
	}
	for key, value := range wrote {
		if _, typed := setting.Fields[key]; !typed {
			continue
		}
		if _, reference := SecretReference(value); reference {
			continue
		}
		if have, found := object[key]; found && reflect.DeepEqual(have, value) {
			delete(object, key)
		}
	}
}

// matches reports whether have holds every value want does. Leaves the CLI
// derives are not compared, and what have holds besides is not looked at.
func matches(have, want any, path, derived []string) bool {
	for _, pattern := range derived {
		if _, ok := credentialFieldMatch(pattern, path); ok {
			return true
		}
	}
	switch w := want.(type) {
	case map[string]any:
		h, ok := have.(map[string]any)
		if !ok {
			return false
		}
		for key, value := range w {
			child := append(slices.Clone(path), key)
			current, found := h[key]
			if !found && !derivedLeaf(derived, child) {
				return false
			}
			if found && !matches(current, value, child, derived) {
				return false
			}
		}
		return true
	case []any:
		h, ok := have.([]any)
		if !ok || len(h) != len(w) {
			return false
		}
		for i := range w {
			if !matches(h[i], w[i], append(slices.Clone(path), strconv.Itoa(i)), derived) {
				return false
			}
		}
		return true
	case json.Number:
		h, ok := have.(json.Number)
		if !ok {
			return false
		}
		a, aErr := w.Float64()
		b, bErr := h.Float64()
		return h == w || aErr == nil && bErr == nil && a == b
	default:
		return reflect.DeepEqual(have, want)
	}
}

func derivedLeaf(derived, path []string) bool {
	return slices.ContainsFunc(derived, func(pattern string) bool {
		_, ok := credentialFieldMatch(pattern, path)
		return ok
	})
}

// typedLeaf reports whether the schema types the leaf at keys.
func typedLeaf(fields map[string]string, keys []string) bool {
	for pattern := range fields {
		if _, match := credentialFieldMatch(pattern, keys); match {
			return true
		}
	}
	return false
}

// within reports whether path is one of the entries, or inside one.
func within(path []string, entries []CredentialEntry) bool {
	return slices.ContainsFunc(entries, func(e CredentialEntry) bool {
		return len(path) >= len(e.Path) && slices.Equal(path[:len(e.Path)], e.Path)
	})
}

// decodeJSON is content decoded with its numbers as written, so rewriting a
// file the CLI keeps other state in changes none of them.
func decodeJSON(content string) (any, bool) {
	decoder := json.NewDecoder(strings.NewReader(content))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	return tree, true
}

// lookup is the value at path in a decoded JSON document, and whether there
// is one.
func lookup(tree any, path []string) (any, bool) {
	for _, key := range path {
		switch v := tree.(type) {
		case map[string]any:
			child, ok := v[key]
			if !ok {
				return nil, false
			}
			tree = child
		case []any:
			n, err := strconv.Atoi(key)
			if err != nil || n < 0 || n >= len(v) {
				return nil, false
			}
			tree = v[n]
		default:
			return nil, false
		}
	}
	return tree, true
}

// set is tree with value at path, making the objects on the way, and whether
// the path fits the tree. A list's element past its end is added at its end.
func set(tree any, path []string, value any) (any, bool) {
	if len(path) == 0 {
		return value, true
	}
	key := path[0]
	if n, err := strconv.Atoi(key); err == nil {
		if _, isObject := tree.(map[string]any); !isObject {
			list, ok := tree.([]any)
			if !ok && tree != nil {
				return tree, false
			}
			if n >= len(list) {
				child, ok := set(nil, path[1:], value)
				return append(list, child), ok
			}
			child, ok := set(list[n], path[1:], value)
			list[n] = child
			return list, ok
		}
	}
	object, ok := tree.(map[string]any)
	if !ok {
		if tree != nil {
			return tree, false
		}
		object = map[string]any{}
	}
	child, ok := set(object[key], path[1:], value)
	if ok {
		object[key] = child
	}
	return object, ok
}
