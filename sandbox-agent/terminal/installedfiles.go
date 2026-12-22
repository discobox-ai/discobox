package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sync"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

// InstalledFiles is the digest of the content last delivered at each path of
// a harness's files that is not a credential document. The installer writes
// such a file again only when it is missing or its delivered content differs
// from what was last delivered there, so an edit made in the box lasts until
// the file changes on the harness config (the sponsor's decision on PR
// #2639). It is kept beside the database, on the box's data volume, which the
// run user cannot write, so it outlives the agent's restarts and a repair.
//
// A box an earlier agent ran has its files but no record. Its first record
// is seeded from what that agent last delivered (SeedInstalledFiles), so the
// box keeps each file whose content the config has not changed since.
type InstalledFiles struct {
	mu      sync.Mutex
	path    string
	digests map[string]string
}

// LoadInstalledFiles reads the record at path; an empty path keeps it in
// memory only. A record that does not read starts empty, so every file is
// written once more.
func LoadInstalledFiles(path string) *InstalledFiles {
	f := &InstalledFiles{path: path, digests: map[string]string{}}
	if path == "" {
		return f
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read the installed harness files; writing each again", "error", err)
		}
		return f
	}
	var stored struct {
		Digests map[string]string `json:"digests"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		slog.Warn("read the installed harness files; writing each again", "error", err)
		return f
	}
	maps.Copy(f.digests, stored.Digests)
	return f
}

// Current reports whether content is what was last delivered at path.
func (f *InstalledFiles) Current(path, content string) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	digest, ok := f.digests[path]
	return ok && digest == contentDigest(content)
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
	if f.path == "" {
		return nil
	}
	return writeInstalledFiles(f.path, f.digests)
}

// SeedInstalledFiles writes the first record at path for a box an agent from
// before ADR 26-12-18-506 ran, from that agent's save-back checkpoint, the
// file checkpoint. Its baseline holds every harness file it last delivered,
// and the record takes the digest of each. A file the box edited then lasts
// while the config delivers the same content, and a file the config changed
// since is written, as for any box. An existing record, or a missing
// checkpoint, seeds nothing: a harness that had no save-back left no
// checkpoint, and that agent rewrote its files at each launch. A checkpoint
// that does not parse never will, so it seeds nothing either. Any other
// failure is returned, and the caller fails its start rather than let a
// launch write the files unseeded; it removes the checkpoint only after.
func SeedInstalledFiles(path, checkpoint string) error {
	if _, err := os.Lstat(path); err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := os.ReadFile(checkpoint)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var older struct {
		Baseline struct {
			Files []struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			} `json:"files"`
		} `json:"baseline"`
	}
	if err := json.Unmarshal(data, &older); err != nil {
		slog.Warn("read an older agent's checkpoint; seeding nothing", "error", err)
		return nil
	}
	digests := map[string]string{}
	for _, file := range older.Baseline.Files {
		digests[file.Path] = contentDigest(file.Content)
	}
	return writeInstalledFiles(path, digests)
}

func writeInstalledFiles(path string, digests map[string]string) error {
	data, err := json.Marshal(struct {
		Digests map[string]string `json:"digests"`
	}{digests})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsdurable.WriteFile(path, data, 0o600)
}

func contentDigest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}
