package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

// InstalledFiles is the digest of the content the agent last delivered at
// each path of a harness's files that is not a credential document. The
// installer writes such a file again only when it is missing or its delivered
// content differs from what it last delivered there, so an edit made in the
// box lasts until the file changes on the harness config (the sponsor's
// decision on PR #2639). The record is kept beside the database, on the box's
// data volume, which the run user cannot write, so it outlives the agent's
// restarts and a repair.
//
// A box an earlier agent ran, before the record existed, already has the
// files of each harness a terminal ran with, and the person may have edited
// them since. The record of such a box keeps existing files at every
// harness's first install after the upgrade, since nothing tells which
// harnesses ran before: a path with no digest whose file is there is kept,
// and the content delivered for it is recorded. Any other box's record,
// and any later install, writes a path with no digest, so a file already in a
// fresh box's home still gets the harness config's content.
type InstalledFiles struct {
	mu      sync.Mutex
	path    string
	digests map[string]string
	// keepExisting is that an earlier agent ran in the box before the record
	// was first written (installedFilesRecord.KeepExisting).
	keepExisting bool
	// settled is each harness whose first install has run since
	// (installedFilesRecord.Settled).
	settled map[string]bool
}

// installedFilesRecord is the record as it is kept on disk.
type installedFilesRecord struct {
	Digests map[string]string `json:"digests"`
	// KeepExisting is set when the record is first written, before the
	// agent opens its database, in a box whose database an earlier agent had
	// already made. It never changes after, so a restart of the agent before
	// the first launch decides the same way.
	KeepExisting bool `json:"keepExisting,omitempty"`
	// Settled names each harness whose first install has run (Settle). A
	// file of a settled harness with no digest is one the box made, not one
	// the earlier agent left, so it gets the config's content.
	Settled []string `json:"settled,omitempty"`
}

// LoadInstalledFiles reads the record at path; an empty path keeps it in
// memory only. With no record at path, it writes one at once, keeping
// existing files when olderAgentRan says an earlier agent ran in the box, and
// fails when it cannot: a record not written would leave the next start to
// decide again, after this one's database made the box look older. A record
// that does not read starts empty and keeps nothing, so every file is written
// once more.
func LoadInstalledFiles(path string, olderAgentRan bool) (*InstalledFiles, error) {
	f := &InstalledFiles{path: path, digests: map[string]string{}, settled: map[string]bool{}}
	if path == "" {
		return f, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		f.keepExisting = olderAgentRan
		f.mu.Lock()
		defer f.mu.Unlock()
		if err := f.writeLocked(); err != nil {
			return nil, fmt.Errorf("write the installed harness files' record: %w", err)
		}
		return f, nil
	}
	if err != nil {
		slog.Warn("read the installed harness files; writing each again", "error", err)
		return f, nil
	}
	var stored installedFilesRecord
	if err := json.Unmarshal(data, &stored); err != nil {
		slog.Warn("read the installed harness files; writing each again", "error", err)
		return f, nil
	}
	maps.Copy(f.digests, stored.Digests)
	f.keepExisting = stored.KeepExisting
	for _, id := range stored.Settled {
		f.settled[id] = true
	}
	return f, nil
}

// Delivered reports whether content is what was last delivered at path, and
// whether a file already at path is kept: the record holds no digest for it,
// keeps existing files, and harness's first install has not run. A nil
// record remembers nothing and keeps nothing, so every file is written.
func (f *InstalledFiles) Delivered(harness, path, content string) (current, keep bool) {
	if f == nil {
		return false, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	digest, ok := f.digests[path]
	return ok && digest == contentDigest(content), !ok && f.keepExisting && !f.settled[harness]
}

// Record notes that content was delivered at path, and writes the record down
// when it changed.
func (f *InstalledFiles) Record(path, content string) error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	digest := contentDigest(content)
	if f.digests[path] == digest {
		return nil
	}
	f.digests[path] = digest
	return f.writeLocked()
}

// Settle notes that harness's first install has run in a record that keeps
// existing files, and writes the record down when that changed it.
func (f *InstalledFiles) Settle(harness string) error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.keepExisting || f.settled[harness] {
		return nil
	}
	f.settled[harness] = true
	return f.writeLocked()
}

func (f *InstalledFiles) writeLocked() error {
	if f.path == "" {
		return nil
	}
	settled := slices.Sorted(maps.Keys(f.settled))
	data, err := json.Marshal(installedFilesRecord{Digests: f.digests, KeepExisting: f.keepExisting, Settled: settled})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	return fsdurable.WriteFile(f.path, data, 0o600)
}

func contentDigest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}
