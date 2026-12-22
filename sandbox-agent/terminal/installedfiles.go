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

// InstalledFiles is the digest of the content the agent last wrote at each
// path of a harness's files that is not a credential document. The installer
// writes such a file again only when it is missing or its delivered content
// differs from what it last wrote there, so an edit made in the box lasts
// until the file changes on the harness config (the sponsor's decision on
// PR #2639). It is
// kept beside the database, which the run user cannot write, and outlives
// the agent's restarts.
//
// A box built before this release has no record, so its first launch writes
// each such file once, over any edit made in the box, apart from a create-only
// file that already exists. The sponsor accepted this on PR #2639 (comment
// 7955732616), and the amendment in #2770 adds it to ADR 26-12-18-506 §5.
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

// Current reports whether content is what the agent last wrote at path.
func (f *InstalledFiles) Current(path, content string) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	digest, ok := f.digests[path]
	return ok && digest == contentDigest(content)
}

// Record notes that the agent wrote content at path, and writes the record
// down when it changed.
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
	data, err := json.Marshal(struct {
		Digests map[string]string `json:"digests"`
	}{f.digests})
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
