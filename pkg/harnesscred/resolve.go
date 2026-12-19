package harnesscred

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// ResolveCredential installs explicit JSON bindings in a registered credential
// document. Ordinary settings are always literal, including strings containing
// braces or dollar signs. A reference resolves only at a leaf the document's
// schema types as a secret (ADR 26-12-18-506 §2), and only to a sentinel the
// caller supplies: the sandbox's current ones.
func (d Declaration) ResolveCredential(path, content string, sentinels map[string]string) (string, error) {
	if !d.Credential(path) {
		return content, nil
	}
	var tree any
	if err := json.Unmarshal([]byte(content), &tree); err != nil {
		return "", errors.New("invalid credential JSON")
	}
	fields := d.fields(path)
	var resolve func(v any, keys []string) (any, error)
	resolve = func(v any, keys []string) (any, error) {
		if name, ok := SecretReference(v); ok {
			if !secretLeaf(fields, keys) {
				return nil, errUnregistered
			}
			value := sentinels[name]
			if value == "" {
				return nil, errors.New("credential binding has no sentinel")
			}
			return value, nil
		}
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				next, err := resolve(child, append(slices.Clone(keys), k))
				if err != nil {
					return nil, err
				}
				v[k] = next
			}
		case []any:
			for k, child := range v {
				next, err := resolve(child, append(slices.Clone(keys), strconv.Itoa(k)))
				if err != nil {
					return nil, err
				}
				v[k] = next
			}
		}
		return v, nil
	}
	tree, err := resolve(tree, nil)
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(tree, "", "  ")
	return string(b) + "\n", err
}

// InstallableCredential is what a sandbox installs of a credential document,
// its references resolved. It leaves out every whole entry that references a
// variable with no sentinel or one withheld matches: a client sign-in's own
// variable or one the sign-in displaces (ADR 26-12-15-359 §3). partial says
// whether any entry was left out. Empty content is nothing to install: once
// no reference is left, nor are the top-level fields the document's schema
// names, which only went with a login (Codex's last_refresh).
func (d Declaration) InstallableCredential(file File, sentinels map[string]string, withheld func(env string) bool) (content string, partial bool, err error) {
	content, partial, err = d.WithoutCredentialEntries(file, func(env string) bool {
		return sentinels[env] == "" || withheld(env)
	})
	if err != nil {
		return "", false, err
	}
	if partial {
		refs, err := d.ReferencedSecrets([]File{{Path: file.Path, Content: content}})
		if err != nil {
			return "", true, err
		}
		if len(refs) == 0 {
			if content, err = d.withoutBookkeeping(file.Path, content); err != nil || content == "" {
				return "", true, err
			}
		}
	}
	content, err = d.ResolveCredential(file.Path, content, sentinels)
	return content, partial, err
}

// withoutBookkeeping is a credential document that references no variable,
// less the top-level fields its schema names; empty when no other is left.
func (d Declaration) withoutBookkeeping(path, content string) (string, error) {
	doc, ok := jsonObject[any](content)
	if !ok {
		// Not an object: it holds entries alone, and none is left.
		return "", nil
	}
	for _, setting := range d.CredentialSettings {
		if setting.Path != path {
			continue
		}
		for field := range setting.Fields {
			name, _, _ := strings.Cut(field, ".")
			delete(doc, name)
		}
	}
	if len(doc) == 0 {
		return "", nil
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	return string(b) + "\n", err
}

// jsonObject is content decoded as a JSON object, and whether it is one.
func jsonObject[V any](content string) (map[string]V, bool) {
	var doc map[string]V
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		return nil, false
	}
	return doc, doc != nil
}

// MergeCredential writes an installable credential document into the file a
// sandbox already has: the document's top-level fields replace the file's,
// and the file's other fields stay (ADR 26-12-15-359 §3). When either is not a
// JSON object, the document replaces the file whole.
func MergeCredential(existing, content string) (string, error) {
	into, ok := jsonObject[json.RawMessage](existing)
	from, isObject := jsonObject[json.RawMessage](content)
	if !ok || !isObject {
		return content, nil
	}
	maps.Copy(into, from)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	err := enc.Encode(into)
	return b.String(), err
}
