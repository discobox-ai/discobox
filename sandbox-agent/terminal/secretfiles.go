package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
// The invariant: every login Discobox delivers into a credential document is
// what the document holds, whether what differs is a login made in the box, an
// emptied field or an earlier sentinel (ADR 26-12-23-117). Nothing else of the
// file is reconciled, so a harness that legitimately rewrote its own settings
// keeps them. The logins a CLI keeps in stores of its own are put back by the
// bundle's restore command (restorecommand.go).

// secretFilesInterval is how often the files and the logins the restore
// command owns are compared with what is delivered. A running Claude Code,
// opencode, or omp session uses a restored credential on its next request.
const secretFilesInterval = 30 * time.Second

// RestoreSecretFiles puts this harness's delivered logins back, returning the
// credential documents it changed (FileInstaller.RestoreSecretFiles).
func (s *Service) RestoreSecretFiles(ctx context.Context) ([]string, error) {
	return s.installer.RestoreSecretFiles(ctx, s.harness, s.installEnv())
}

// installEnv is the environment the file installer resolves a home directory
// against, and the whole environment of the bundle's restore command: the same
// base a terminal is created with, minus anything a specific create request
// would have added.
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

// RestoreSecretFiles puts back what this box is delivered wherever it holds
// something else, and returns the credential documents it changed (ADR
// 26-12-23-117). It publishes the launchers' context first, so a sign-in or
// sign-out reaches them while the box runs, then repairs the credential
// documents under the credential lock and runs the bundle's restore command,
// which takes that lock itself.
//
// A sign-in's rules apply as they do to the install (ADR 26-12-15-359 §3): an
// entry a sign-in holds or displaces, or whose variable has no sentinel, is
// not delivered, so is left to the sign-in's writer.
//
// createOnly files are left alone. That flag says the sandbox owns the file
// after its first write, and restoring one would take a file back from the
// harness it was handed to.
func (i FileInstaller) RestoreSecretFiles(ctx context.Context, harness config.Harness, env map[string]string) ([]string, error) {
	home, err := resolveHomeDir(i.HomeDirectory, i.User, env)
	if err != nil {
		if !i.publishes() {
			return nil, nil
		}
		return nil, fmt.Errorf("harness %q has files to restore but %w", harness.ID, err)
	}
	home = filepath.Clean(home)
	restored, run, err := i.restoreFiles(ctx, home, harness)
	if run && len(harness.CredentialRestoreCommand) > 0 {
		err = errors.Join(err, i.runRestoreCommand(ctx, home, harness.CredentialRestoreCommand, env))
	}
	return restored, err
}

// restoreFiles is the credential documents' half of RestoreSecretFiles, under
// the credential lock. run reports whether Discobox has ever had something to
// say to the harness's launchers, which is when the restore command has
// something to compare with.
func (i FileInstaller) restoreFiles(ctx context.Context, home string, harness config.Harness) (restored []string, run bool, err error) {
	release, err := lockCredentials(ctx, home, i.User, 0)
	if err != nil {
		return nil, false, err
	}
	defer release()
	if err := i.publish(home); err != nil {
		return nil, false, err
	}
	_, statErr := os.Lstat(filepath.Join(home, sentinelContextPath))
	run = statErr == nil
	documents, err := i.credentialDocuments(harness)
	if err != nil {
		return nil, run, err
	}
	var failed []error
	for _, document := range documents {
		wrote, err := i.restore(harness.Declaration, home, document, false)
		if err != nil {
			failed = append(failed, fmt.Errorf("harness %q file %q: %w", harness.ID, document.path, err))
			continue
		}
		if wrote {
			restored = append(restored, document.path)
		}
	}
	return restored, run, errors.Join(failed...)
}

// credentialDocument is one declared credential document as this box is to
// have it.
type credentialDocument struct {
	path string
	// configured reports whether the harness is given the file at all. A
	// declared one it isn't given is still restored: a login made in the box
	// can sit in it (ADR 26-12-23-117 §1).
	configured bool
	createOnly bool
	// written is the file as given, delivered what is installed of it, its
	// references resolved, and entries the logins in that.
	written   string
	delivered string
	entries   []harnesscred.CredentialEntry
	// loggedIn reports whether any of the harness's documents delivers a
	// login.
	loggedIn bool
}

// credentialDocuments are the harness's declared credential documents, those
// it is given first and in that order.
func (i FileInstaller) credentialDocuments(harness config.Harness) ([]credentialDocument, error) {
	sentinels, metadata := i.sentinels(), i.metadata()
	withheld := func(env string) bool { return sandboxconfig.Withheld(metadata, env) }
	var documents []credentialDocument
	seen := map[string]bool{}
	loggedIn := false
	for _, file := range harness.Files {
		if !harness.Credential(file.Path) {
			continue
		}
		seen[file.Path] = true
		given := harnesscred.File{Path: file.Path, Content: file.Content}
		unresolved, _, err := harness.WithoutCredentialEntries(given, func(env string) bool {
			return sentinels[env] == "" || withheld(env)
		})
		if err != nil {
			return nil, fmt.Errorf("resolve harness credential file %q: %w", file.Path, err)
		}
		entries, err := harness.CredentialEntries(harnesscred.File{Path: file.Path, Content: unresolved})
		if err != nil {
			return nil, fmt.Errorf("resolve harness credential file %q: %w", file.Path, err)
		}
		delivered, err := harness.InstallableCredential(given, sentinels, withheld)
		if err != nil {
			return nil, fmt.Errorf("resolve harness credential file %q: %w", file.Path, err)
		}
		loggedIn = loggedIn || len(entries) > 0
		documents = append(documents, credentialDocument{
			path: file.Path, configured: true, createOnly: file.CreateOnly,
			written: file.Content, delivered: delivered, entries: entries,
		})
	}
	for _, path := range harness.CredentialFiles {
		if !seen[path] {
			documents = append(documents, credentialDocument{path: path})
		}
	}
	for n := range documents {
		documents[n].loggedIn = loggedIn
	}
	return documents, nil
}

// restore puts one credential document back, and reports whether it changed
// it. install is an install at terminal create or revive, which also writes
// what a file the harness is given holds besides its logins, and creates it
// when it delivers none.
func (i FileInstaller) restore(declaration harnesscred.Declaration, home string, document credentialDocument, install bool) (bool, error) {
	path, err := homeRelativePath(home, document.path)
	if err != nil {
		return false, err
	}
	// What is read and written from here on is where the path leads, so a
	// link stays a link.
	root, relative, err := resolveInHome(home, path)
	if err != nil {
		return false, err
	}
	path = filepath.Join(root, relative)
	onDisk, err := readInHome(root, relative)
	if errors.Is(err, fs.ErrNotExist) {
		if document.delivered == "" || !install && (document.createOnly || len(document.entries) == 0) {
			return false, nil
		}
		return true, writeHarnessFile(path, document.delivered, document.createOnly, nil, i.uid(), i.gid())
	}
	if err != nil {
		return false, err
	}
	if document.createOnly {
		return false, nil
	}
	sentinels := slices.Collect(maps.Values(i.sentinels()))
	current := func(value string) bool { return value != "" && slices.Contains(sentinels, value) }
	content, action := declaration.Restore(harnesscred.Restore{
		Path:      document.path,
		Existing:  string(onDisk),
		Delivered: document.delivered,
		Entries:   document.entries,
		Written:   document.written,
		LoggedIn:  document.loggedIn,
		Current:   current,
		Stale: func(value string) bool {
			return !current(value) && i.History != nil && i.History.DeliveredAny(value)
		},
		Install: install && document.configured,
	})
	// A CLI keeps state in these files too, such as Claude Code's
	// .claude.json, and takes no lock of ours: one it changed since it was
	// read is left for the next pass rather than written over.
	switch action {
	case harnesscred.RestoreWrite:
		err = writeHarnessFile(path, content, false, onDisk, i.uid(), i.gid())
	case harnesscred.RestoreRemove:
		err = removeUnchanged(path, onDisk)
	default:
		return false, nil
	}
	if errors.Is(err, errChangedUnderneath) {
		return false, nil
	}
	return err == nil, err
}

// errChangedUnderneath is a file that changed between being read and being
// replaced.
var errChangedUnderneath = errors.New("the file changed while it was being restored")

// errLinksOutOfHome is a credential path that a link takes out of the home.
// The agent reads as root and writes what it read back as the box's user, so
// such a file is neither read nor written.
var errLinksOutOfHome = errors.New("a link leads out of the home directory, so the file is left alone")

// maxLinks is how many links resolveInHome follows, as many as Linux does.
const maxLinks = 40

// resolveInHome follows the links on path, which is under home, and returns
// home with its own links followed and where path leads relative to that. A
// link may be relative or absolute as long as it stays in the home, and the
// file it leads to need not exist.
func resolveInHome(home, path string) (root, relative string, err error) {
	root, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", "", err
	}
	relative, err = filepath.Rel(home, path)
	if err != nil {
		return "", "", err
	}
	separator := string(filepath.Separator)
	current, pending, links := root, strings.Split(relative, separator), 0
	for len(pending) > 0 {
		// Join cleans "" and ".", and takes ".." from a path whose links
		// are already followed.
		next := filepath.Join(current, pending[0])
		pending = pending[1:]
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) || err == nil && info.Mode()&fs.ModeSymlink == 0 {
			current = next
			continue
		}
		if err != nil {
			return "", "", err
		}
		if links++; links > maxLinks {
			return "", "", fmt.Errorf("%s: too many links", path)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", "", err
		}
		if filepath.IsAbs(target) {
			volume := filepath.VolumeName(target)
			current, target = volume+separator, target[len(volume):]
		}
		pending = append(strings.Split(filepath.FromSlash(target), separator), pending...)
	}
	relative, err = filepath.Rel(root, current)
	if err != nil || !filepath.IsLocal(relative) {
		return "", "", errLinksOutOfHome
	}
	return root, relative, nil
}

// readInHome reads relative under root, a home, through a handle that refuses
// a link out of it, one swapped in since the path was resolved included.
func readInHome(root, relative string) ([]byte, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.ReadFile(relative)
}

// unchanged fails with errChangedUnderneath unless path still holds content.
func unchanged(path string, content []byte) error {
	now, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil || !bytes.Equal(now, content) {
		return errChangedUnderneath
	}
	return nil
}

func removeUnchanged(path string, content []byte) error {
	if err := unchanged(path, content); err != nil {
		return err
	}
	return os.Remove(path)
}
