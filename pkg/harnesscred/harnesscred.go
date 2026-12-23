// Package harnesscred is a harness's credential documents: the files it
// declares as holding a login (Declaration), whose {"$secret": NAME} leaves a
// sandbox resolves to the sentinels it was delivered, and nothing else of the
// file (ADR 26-10-30-457, ADR 26-12-18-506 §2). It has no IO. A credential
// document carries sentinels, never a credential's value, and is still
// never logged.
package harnesscred

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// MaxBytes bounds the documents a box is delivered for one harness.
const MaxBytes = 2 << 20

// Declaration is the credential documents a harness bundle declares, in its
// `harness` (credentialFiles, credentialSettings). It is registered from the
// bundle's label, never from anything a sandbox sends.
type Declaration struct {
	// CredentialFiles are the home-relative paths of the files whose
	// {"$secret": NAME} leaves resolve. Every other file is literal.
	CredentialFiles []string `json:"credentialFiles,omitempty"`
	// CredentialSettings give a credential file the leaves it may hold, and
	// which of them may hold a reference.
	CredentialSettings []Setting `json:"credentialSettings,omitempty"`
	// CredentialRestoreCommand is what puts the logins the harness's CLI
	// keeps in its own stores back: its sign-ins and database logins, which
	// only the bundle knows how to write (ADR 26-12-23-117 §2). The sandbox
	// agent runs it as the box's user every restore pass, and the launcher
	// before the CLI starts. Empty when the credential files are all there is.
	CredentialRestoreCommand []string `json:"credentialRestoreCommand,omitempty"`
}

// Setting is a credential document's schema: Fields maps each leaf, a dotted
// path in which `*` stands for any one segment, to its type.
type Setting struct {
	Path   string            `json:"path"`
	Format string            `json:"format"`
	Fields map[string]string `json:"fields,omitempty"`
	// Exclude and CreateOnly are read from a bundle built for save-back, and
	// mean nothing to a credential document.
	Exclude    []string `json:"exclude,omitempty"`
	CreateOnly bool     `json:"createOnly,omitempty"`
	// Competing are the top-level fields of the file the CLI would use
	// instead of a delivered login. A restore writes back one the delivered
	// document sets. It removes one the document does not set, unless it holds
	// a secret and every secret in it is a current sentinel (ADR 26-12-23-117
	// §1).
	Competing []string `json:"competing,omitempty"`
	// Derived are the leaves, as patterns like those of Fields, that the CLI
	// derives from a delivered login and stores itself. They are never a
	// difference.
	Derived []string `json:"derived,omitempty"`
}

// File is one file a box is given.
type File struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	CreateOnly bool   `json:"createOnly,omitempty"`
}

// fieldTypes are the types a credential document's leaf may declare. A
// secret kind may hold a reference.
var fieldTypes = []string{"string", "number", "boolean", "string-array", "secret", "placeholder", "secret-or-placeholder", "secret-or-null", "id-token"}

var envPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// HomePath reports whether p is a clean path relative to a home directory.
func HomePath(p string) bool {
	return p != "" && p != "." && !strings.ContainsAny(p, "\\\x00") && !strings.HasPrefix(p, "/") && path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../")
}

// Credential reports whether the file at p is a declared credential document.
func (d Declaration) Credential(p string) bool {
	return slices.Contains(d.CredentialFiles, p)
}

// Empty reports whether the declaration names no credential document.
func (d Declaration) Empty() bool {
	return len(d.CredentialFiles) == 0 && len(d.CredentialSettings) == 0
}

// Validate refuses a declaration whose paths are not home-relative or repeat,
// whose schema names a file it does not declare, or whose field has a type
// this package does not know.
func (d Declaration) Validate() error {
	seen := map[string]bool{}
	for _, p := range d.CredentialFiles {
		if !HomePath(p) || seen[p] {
			return fmt.Errorf("invalid or duplicate credential file %q", p)
		}
		seen[p] = true
	}
	if len(d.CredentialRestoreCommand) > 0 && d.CredentialRestoreCommand[0] == "" {
		return errors.New("the credential restore command names no program")
	}
	// A layer's declaration replaces the one beneath it only when it names a
	// credential document, so a command with none would be dropped.
	if len(d.CredentialRestoreCommand) > 0 && len(d.CredentialFiles) == 0 {
		return errors.New("a credential restore command needs a credential file")
	}
	schemas := map[string]bool{}
	for _, s := range d.CredentialSettings {
		if !seen[s.Path] || schemas[s.Path] {
			return fmt.Errorf("credential settings for %q, which is not a credential file or has settings already", s.Path)
		}
		schemas[s.Path] = true
		if s.Format != "json" {
			return fmt.Errorf("credential file %q: a credential document is JSON", s.Path)
		}
		for _, field := range s.Competing {
			if field == "" || strings.Contains(field, ".") {
				return fmt.Errorf("credential file %q: competing field %q is not a top-level field", s.Path, field)
			}
		}
		for _, field := range s.Derived {
			if !fieldPattern(field) {
				return fmt.Errorf("credential file %q: invalid derived field %q", s.Path, field)
			}
		}
		for field, kind := range s.Fields {
			if !fieldPattern(field) {
				return fmt.Errorf("credential file %q: invalid field %q", s.Path, field)
			}
			if !slices.Contains(fieldTypes, kind) {
				return fmt.Errorf("credential file %q: field %q has unsupported type %q", s.Path, field, kind)
			}
		}
	}
	return nil
}

// fieldPattern reports whether field is a well-formed dotted path pattern.
func fieldPattern(field string) bool {
	return field != "" && !strings.Contains(field, "..") && !strings.HasPrefix(field, ".") && !strings.HasSuffix(field, ".")
}

// setting is the schema of the credential document at p.
func (d Declaration) setting(p string) Setting {
	for _, s := range d.CredentialSettings {
		if s.Path == p {
			return s
		}
	}
	return Setting{}
}

// Typed reports whether the schema names any field of the credential
// document at p. A document it doesn't type can hold no reference, so
// nothing in it tells a delivered sentinel from a login made in the box.
func (d Declaration) Typed(p string) bool { return len(d.fields(p)) > 0 }

// fields is the schema of the credential document at p.
func (d Declaration) fields(p string) map[string]string { return d.setting(p).Fields }

// secretLeaf reports whether a reference may sit at the leaf at keys of the
// document whose schema is fields: only a leaf the schema types as a secret
// kind may hold one.
func secretLeaf(fields map[string]string, keys []string) bool {
	kind, found := fields[strings.Join(keys, ".")]
	if !found {
		for pattern, k := range fields {
			if _, match := credentialFieldMatch(pattern, keys); match {
				kind, found = k, true
				break
			}
		}
	}
	return found && (kind == "secret" || kind == "secret-or-null" || kind == "secret-or-placeholder")
}

// errUnregistered is a reference at a leaf the schema does not type as a
// secret.
var errUnregistered = errors.New("unregistered credential binding")

// NumberedAccount reports whether env is a numbered account of the
// variable base: base, an underscore, and digits (CLAUDE_CODE_OAUTH_TOKEN_2).
// Case matters; a caller that holds names in any case folds both first.
func NumberedAccount(env, base string) bool {
	suffix, ok := strings.CutPrefix(env, base+"_")
	return ok && base != "" && suffix != "" && strings.Trim(suffix, "0123456789") == ""
}

// Variable is a variable a harness declares, and the one-of group it is in,
// empty when it is in none.
type Variable struct {
	Name  string
	OneOf string
}

// SignInCovers reports whether a sign-in at envName covers name among the
// variables a harness declares: name is envName, another variable of
// envName's one-of group, or a numbered form (NAME_2) of either (ADR
// 26-12-15-359 §3). The server reads it to decide what nothing but a sign-in
// may save, and the console to decide whether signing in again replaces a
// refused credential.
func SignInCovers(declared []Variable, envName, name string) bool {
	group := ""
	for _, v := range declared {
		if v.Name == envName {
			group = v.OneOf
		}
	}
	bases := []string{envName}
	if group != "" {
		for _, v := range declared {
			if v.OneOf == group && v.Name != envName {
				bases = append(bases, v.Name)
			}
		}
	}
	for _, base := range bases {
		if name == base || NumberedAccount(name, base) {
			return true
		}
	}
	return false
}

// CredentialVariable returns the variable of declared — the variables a
// harness declares for a credential — that name is, or is a numbered
// account of (NAME_2). Case does not matter: a Windows discobox's variables
// are one name in any case. It decides where a plain value set on a harness
// is refused and never delivered (ADR 26-12-15-359 §4), so it errs toward a
// match: every declared variable counts, multiple accounts or not.
func CredentialVariable(name string, declared []string) (string, bool) {
	upper := strings.ToUpper(name)
	for _, base := range declared {
		if base == "" {
			continue
		}
		if folded := strings.ToUpper(base); upper == folded || NumberedAccount(upper, folded) {
			return base, true
		}
	}
	return "", false
}
