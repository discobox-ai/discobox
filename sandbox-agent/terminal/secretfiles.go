package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
)

// A harness that authenticates from a file reads a sentinel the proxy swaps on
// the way out (harness.SecretDeliveryFile). The file is installed once, at
// terminal create and revive, because the sentinel does not expire and nothing
// in the sandbox has a reason to rewrite it.
//
// A harness does have a reason: an upstream 401. Claude Code reads a 401 as an
// expired login and rewrites ~/.claude/.credentials.json with the credential
// fields emptied, keeping the rest. It then tries to refresh, which cannot
// work — the refresh token it was handed is a placeholder, because refreshing
// happens in the control plane. So one 401 the sandbox did nothing to cause (a
// rotated access token, a blip in resolution) logs the harness out for the life
// of the sandbox, while the credential the file pointed at is still good.
//
// Restoring the file is what makes that recoverable: the sentinel is durable,
// so resolving the credential document puts the harness back where it started. It does
// not un-log-out a running process — Claude Code caches that decision until it
// restarts — but it makes the next launch a signed-in one instead of leaving
// every launch after the first 401 logged out.
//
// The invariant is narrow on purpose: an entry of a declared credential
// document delivered with a sentinel still holds it, unless the box logged in
// itself. Nothing else about the file is reconciled, so a harness that
// legitimately rewrote its own settings keeps them.

// secretFilesInterval is how often the files are re-checked. Latency does not
// matter the way it does for a config watcher: the harness that cleared the
// file has already cached its own logged-out state, so what this loop restores
// is the *next* launch, not the running one.
const secretFilesInterval = 30 * time.Second

// RestoreSecretFiles repairs this harness's credential documents whose
// delivered sentinel has gone missing from the file on disk, returning the
// paths it wrote (FileInstaller.RestoreSecretFiles).
func (s *Service) RestoreSecretFiles(ctx context.Context) ([]string, error) {
	return s.installer.RestoreSecretFiles(ctx, s.harness, s.installEnv())
}

// installEnv is the environment the file installer resolves a home directory
// against: the same base a terminal is created with, minus anything a specific
// create request would have added. Home is all it reads it for.
func (s *Service) installEnv() map[string]string {
	return s.execs.Environment(nil, s.defaultUser)
}

// WatchSecretFiles keeps the harness's sentinel-bearing files intact for as
// long as ctx lives. It returns when ctx is done.
func (s *Service) WatchSecretFiles(ctx context.Context, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	// Metadata can name a sign-in later, and a sentinel can change, so a
	// harness with no credential files keeps watching too: its launchers
	// read the context this publishes.
	if s.harness.ID == "" {
		return
	}
	ticker := time.NewTicker(secretFilesInterval)
	defer ticker.Stop()
	for {
		restored, err := s.RestoreSecretFiles(ctx)
		if err != nil {
			logger.Warn("restore harness secret files", "error", err)
		}
		for _, path := range restored {
			// Not necessarily "cleared": at boot this also covers the file not
			// being installed yet, which is the same write either way.
			logger.Info("restored harness credential file", "path", path)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RestoreSecretFiles repairs the entries of each declared credential document
// this box was delivered that lost their sentinel, and returns the paths it
// wrote (ADR 26-12-18-506 §5). It publishes the launchers' context first, so a
// sign-in or sign-out reaches them while the box runs.
//
// Only an entry whose delivered form carries a sentinel is considered, so a
// document delivered with none is never restored. A file any of whose secret
// leaves holds a value that is neither empty nor a sentinel this box was
// delivered for its variable holds a login made in the box, and is left alone
// whole: a CLI that logs in may change other entries of its file too, so
// judging each entry alone could undo part of that login. Otherwise each
// considered entry whose secret leaves do not all hold the current sentinel
// (absent, emptied, or holding an earlier one) is written back as delivered,
// and the rest of the file is kept. A missing file is every entry absent.
//
// A sign-in's rules apply as they do to the install (ADR 26-12-15-359 §3):
// an entry a sign-in holds or displaces, or whose variable has no sentinel,
// is not delivered, so not considered.
//
// createOnly files are left alone. That flag says the sandbox owns the file
// after its first write, and restoring one would take a file back from the
// harness it was handed to. A credential delivered that way is delivered once
// by contract; reconciling it would break the contract rather than the bug.
func (i FileInstaller) RestoreSecretFiles(_ context.Context, harness config.Harness, env map[string]string) ([]string, error) {
	home, err := resolveHomeDir(i.HomeDirectory, i.User, env)
	if err != nil {
		if !i.publishes() {
			return nil, nil
		}
		return nil, fmt.Errorf("harness %q has files to restore but %w", harness.ID, err)
	}
	home = filepath.Clean(home)
	release, err := lockCredentials(home, i.User)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := i.publish(home); err != nil {
		return nil, err
	}
	sentinels := i.sentinels()
	if len(sentinels) == 0 {
		return nil, nil
	}
	var restored []string
	for _, file := range harness.Files {
		if !harness.Credential(file.Path) || file.CreateOnly {
			continue
		}
		path, err := homeRelativePath(home, file.Path)
		if err != nil {
			return restored, fmt.Errorf("harness %q file %q: %w", harness.ID, file.Path, err)
		}
		wrote, err := i.restore(harness.Declaration, path, file, sentinels)
		if err != nil {
			return restored, fmt.Errorf("harness %q file %q: %w", harness.ID, file.Path, err)
		}
		if wrote {
			restored = append(restored, file.Path)
		}
	}
	return restored, nil
}

// restore repairs one credential document at path, and reports whether it
// wrote it.
func (i FileInstaller) restore(declaration harnesscred.Declaration, path string, file config.HarnessFile, sentinels map[string]string) (bool, error) {
	delivered, entries, err := deliveredEntries(declaration, file, sentinels, i.metadata())
	if err != nil || len(entries) == 0 {
		return false, err
	}
	onDisk, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		content, install, err := i.credential(declaration, path, file)
		if err != nil || !install {
			return false, err
		}
		return true, writeHarnessFile(path, content, false, i.uid(), i.gid())
	}
	if err != nil {
		return false, err
	}
	if i.boxOwns(declaration, file.Path, entries, onDisk, sentinels) {
		return false, nil
	}
	// A file that is not JSON is not one this document can merge into.
	var tree any
	if err := json.Unmarshal(onDisk, &tree); err != nil {
		return false, nil //nolint:nilerr // nothing to restore into, which is not a failure
	}
	var template any
	if err := json.Unmarshal([]byte(delivered), &template); err != nil {
		return false, err
	}
	changed := false
	for _, entry := range entries {
		current := true
		for _, leaf := range entry.Leaves {
			if value, ok := jsonAt(tree, leaf.Path); !ok || value != sentinels[leaf.Env] {
				current = false
			}
		}
		if current {
			continue
		}
		want, _ := jsonAt(template, entry.Path)
		want = resolveEntry(want, entry.Path, entry.Leaves, sentinels)
		var ok bool
		if tree, ok = jsonSet(tree, entry.Path, want); !ok {
			// The file's shape is not the document's: nothing in it is a
			// login (above), so it is written whole, as delivered.
			content, install, err := i.credential(declaration, path, file)
			if err != nil || !install {
				return false, err
			}
			return true, writeHarnessFile(path, content, false, i.uid(), i.gid())
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	content, err := json.MarshalIndent(tree, "", "  ")
	if err != nil {
		return false, err
	}
	return true, writeHarnessFile(path, string(content)+"\n", false, i.uid(), i.gid())
}

// boxOwns reports whether the credential document on disk at path is the
// box's own: one whose schema types no field, one that no longer reads as
// JSON, or one any of whose secret leaves holds a login made in the box. A
// leaf holds no login when it is empty, holds one of Discobox's placeholders
// (harnesscred.Placeholder), holds a {"$secret": NAME} reference an agent
// wrote without resolving it, or holds a sentinel this box was delivered for
// that leaf's variable. entries are the delivered document's, which name each
// leaf's variable.
func (i FileInstaller) boxOwns(declaration harnesscred.Declaration, path string, entries []harnesscred.CredentialEntry, onDisk []byte, sentinels map[string]string) bool {
	if !declaration.Typed(path) {
		// Nothing in an untyped document, such as Copilot's config.json,
		// can be told apart, so the one there is the box's: a /login
		// writes into it.
		return true
	}
	values, err := declaration.SecretValues(harnesscred.File{Path: path, Content: string(onDisk)})
	if err != nil {
		return true
	}
	variable := map[string]string{}
	for _, entry := range entries {
		for _, leaf := range entry.Leaves {
			variable[strings.Join(leaf.Path, ".")] = leaf.Env
		}
	}
	for _, v := range values {
		if v.Value == nil || v.Value == "" || harnesscred.Placeholder(v.Value) {
			continue
		}
		if _, ok := harnesscred.SecretReference(v.Value); ok {
			// Discobox's own reference, written literally by an agent that
			// read no credential declaration (ADR 26-12-18-506 §6): the
			// install replaces it with the sentinel.
			continue
		}
		value, ok := v.Value.(string)
		if !ok {
			return true
		}
		if name, declared := variable[strings.Join(v.Path, ".")]; declared {
			if !i.delivered(sentinels, name, value) {
				return true
			}
		} else if !i.deliveredAny(sentinels, value) {
			// A leaf the delivered document does not have, such as an
			// entry a sign-in's writer added: any sentinel of this box's
			// is still not a login made in it.
			return true
		}
	}
	return false
}

// deliveredEntries is the credential document as the box is delivered it,
// its references unresolved so each entry still names its variable, and its
// entries, which sit where the install puts them, a list's elements included.
func deliveredEntries(declaration harnesscred.Declaration, file config.HarnessFile, sentinels map[string]string, metadata map[string]sandboxconfig.SecretMetadata) (string, []harnesscred.CredentialEntry, error) {
	delivered, _, err := declaration.WithoutCredentialEntries(harnesscred.File{Path: file.Path, Content: file.Content}, func(env string) bool {
		return sentinels[env] == "" || sandboxconfig.Withheld(metadata, env)
	})
	if err != nil {
		return "", nil, err
	}
	entries, err := declaration.CredentialEntries(harnesscred.File{Path: file.Path, Content: delivered})
	return delivered, entries, err
}

// delivered reports whether value is a sentinel this box was delivered for
// name: its current one or an earlier one.
func (i FileInstaller) delivered(sentinels map[string]string, name, value string) bool {
	return value == sentinels[name] || (i.History != nil && i.History.Delivered(name, value))
}

// deliveredAny reports whether value is a sentinel this box was delivered for
// any variable.
func (i FileInstaller) deliveredAny(sentinels map[string]string, value string) bool {
	for _, sentinel := range sentinels {
		if value == sentinel {
			return true
		}
	}
	return i.History != nil && i.History.DeliveredAny(value)
}

// resolveEntry is an entry of the delivered document, at path, with each of
// its references replaced by its variable's current sentinel.
func resolveEntry(entry any, path []string, leaves []harnesscred.CredentialLeaf, sentinels map[string]string) any {
	for _, leaf := range leaves {
		entry, _ = jsonSet(entry, leaf.Path[len(path):], sentinels[leaf.Env])
	}
	return entry
}

// jsonAt is the value at path in a decoded JSON document, and whether there
// is one.
func jsonAt(tree any, path []string) (any, bool) {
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

// jsonSet is tree with value at path, making the objects on the way, and
// whether the path fits the tree. A list's element past its end is added at
// its end.
func jsonSet(tree any, path []string, value any) (any, bool) {
	if len(path) == 0 {
		return value, true
	}
	key := path[0]
	if _, err := strconv.Atoi(key); err == nil {
		list, ok := tree.([]any)
		if !ok && tree != nil {
			return tree, false
		}
		n, _ := strconv.Atoi(key)
		if n >= len(list) {
			child, ok := jsonSet(nil, path[1:], value)
			return append(list, child), ok
		}
		child, ok := jsonSet(list[n], path[1:], value)
		list[n] = child
		return list, ok
	}
	object, ok := tree.(map[string]any)
	if !ok {
		if tree != nil {
			return tree, false
		}
		object = map[string]any{}
	}
	child, ok := jsonSet(object[key], path[1:], value)
	object[key] = child
	return object, ok
}
