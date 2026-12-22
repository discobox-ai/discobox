package terminal

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// The bounds of the sentinel history: how many sentinels one variable keeps,
// its oldest dropped first, and how many variables have one. A sentinel the
// history no longer holds reads as a login made in the box, so the restore
// loop leaves its file alone: the bounds fail toward keeping a file.
const (
	maxSentinelsPerVariable = 32
	maxSentinelVariables    = 128
)

// SentinelHistory is every sentinel this box was delivered, per variable
// (ADR 26-12-18-506 §5). The restore loop reads it to tell a sentinel it
// delivered earlier from a login made in the box, and the launchers read it
// (knownSentinels in harness-sentinels.json) to tell the same in their own
// stores. It is kept in a file the run user cannot write, so a value the user
// put there cannot make the loop overwrite their login, and it outlives the
// agent and the box's restarts, since a home keeps an earlier sentinel across
// both.
type SentinelHistory struct {
	mu    sync.Mutex
	path  string
	known map[string][]string
}

// LoadSentinelHistory reads the history at path; an empty path keeps it in
// memory only. A history that does not read starts empty, which leaves alone
// any file holding a sentinel it lost.
func LoadSentinelHistory(path string) *SentinelHistory {
	h := &SentinelHistory{path: path, known: map[string][]string{}}
	if path == "" {
		return h
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read the sentinel history; starting it empty", "error", err)
		}
		return h
	}
	var stored struct {
		Known map[string][]string `json:"known"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		slog.Warn("read the sentinel history; starting it empty", "error", err)
		return h
	}
	for name, values := range stored.Known {
		for _, value := range values {
			h.add(name, value)
		}
	}
	return h
}

// Record adds the sentinels the box is delivered now, and returns the whole
// history. It writes the history down when it grew.
func (h *SentinelHistory) Record(current map[string]string) (map[string][]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	changed := false
	for _, name := range slices.Sorted(maps.Keys(current)) {
		changed = h.add(name, current[name]) || changed
	}
	known := make(map[string][]string, len(h.known))
	for name, values := range h.known {
		known[name] = slices.Clone(values)
	}
	if !changed {
		return known, nil
	}
	return known, h.save(known)
}

// save writes known down at the history's path, if it has one.
func (h *SentinelHistory) save(known map[string][]string) error {
	if h.path == "" {
		return nil
	}
	data, err := json.Marshal(struct {
		Known map[string][]string `json:"known"`
	}{known})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(h.path), 0o700); err != nil {
		return err
	}
	return fsdurable.WriteFile(h.path, data, 0o600)
}

// ImportCaptureSentinels adds to the history at path the sentinels an agent
// from before ADR 26-12-18-506 recorded in its save-back checkpoint, the
// file checkpoint, so a credential file still holding one of them is
// recognized as delivered and repaired rather than kept as a login made in
// the box. A missing checkpoint imports nothing.
func ImportCaptureSentinels(path, checkpoint string) error {
	data, err := os.ReadFile(checkpoint)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var older struct {
		Sentinels      map[string]string   `json:"sentinels"`
		KnownSentinels map[string][]string `json:"knownSentinels"`
	}
	if err := json.Unmarshal(data, &older); err != nil {
		return err
	}
	h := LoadSentinelHistory(path)
	h.mu.Lock()
	defer h.mu.Unlock()
	changed := false
	for _, name := range slices.Sorted(maps.Keys(older.KnownSentinels)) {
		for _, value := range older.KnownSentinels[name] {
			changed = h.add(name, value) || changed
		}
	}
	// The sentinel delivered last goes in last, so the bound drops it last.
	for _, name := range slices.Sorted(maps.Keys(older.Sentinels)) {
		changed = h.add(name, older.Sentinels[name]) || changed
	}
	if !changed {
		return nil
	}
	return h.save(h.known)
}

// add puts value in name's history, and reports whether it was not there.
func (h *SentinelHistory) add(name, value string) bool {
	if value == "" || slices.Contains(h.known[name], value) {
		return false
	}
	if h.known[name] == nil && len(h.known) >= maxSentinelVariables {
		return false
	}
	values := append(h.known[name], value)
	if len(values) > maxSentinelsPerVariable {
		values = slices.Clone(values[len(values)-maxSentinelsPerVariable:])
	}
	h.known[name] = values
	return true
}

// Delivered reports whether value is a sentinel this box was delivered for
// name.
func (h *SentinelHistory) Delivered(name, value string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return value != "" && slices.Contains(h.known[name], value)
}

// DeliveredAny reports whether value is a sentinel this box was delivered
// for any variable.
func (h *SentinelHistory) DeliveredAny(value string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, values := range h.known {
		if value != "" && slices.Contains(values, value) {
			return true
		}
	}
	return false
}

// sentinelContextPath is the launchers' context, under the home directory.
const sentinelContextPath = ".config/discobox/harness-sentinels.json"

// publishSentinelContext writes the context a harness's launchers read,
// sentinelContextPath, for the run user, unless it already says the same:
// the sentinels the box is delivered now, every one it was delivered
// (knownSentinels), and the variables' metadata, which says which are
// sign-ins (ADR 26-12-15-359 §3) and what a bound login was recorded to be
// (ADR 26-12-03-730). None of it is a credential.
func publishSentinelContext(home string, user *execs.User, sentinels map[string]string, known map[string][]string, metadata map[string]sandboxconfig.SecretMetadata) error {
	const path = sentinelContextPath
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	if sentinels == nil {
		sentinels = map[string]string{}
	}
	if known == nil {
		known = map[string][]string{}
	}
	data, err := json.Marshal(struct {
		Sentinels      map[string]string                       `json:"sentinels"`
		KnownSentinels map[string][]string                     `json:"knownSentinels"`
		Metadata       map[string]sandboxconfig.SecretMetadata `json:"metadata,omitempty"`
	}{sentinels, known, metadata})
	if err != nil {
		return err
	}
	if len(data) > 256<<10 {
		return errors.New("sentinel context exceeds limit")
	}
	if current, err := root.ReadFile(path); err == nil && bytes.Equal(current, data) {
		// Unchanged: the restore loop publishes at every tick.
		return nil
	}
	if err := userConfigDir(root, user); err != nil {
		return err
	}
	file, err := fsdurable.CreateIn(root, path, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Discard() }()
	if err = chownToRunUser(file.File, user); err != nil {
		return err
	}
	if _, err = file.Write(data); err != nil {
		return err
	}
	return file.Commit()
}

// CaptureStateDirectory is where an agent from before ADR 26-12-18-506 kept
// save-back's private state.
const CaptureStateDirectory = "/run/discobox/harness-capture"

// RemoveCaptureState empties each of dirs, the state an agent from before ADR
// 26-12-18-506 kept for save-back, which this agent never reads (§1). The
// directories themselves stay: the recovery directory is a volume of its own
// in a box built to hold it.
func RemoveCaptureState(dirs ...string) error {
	var errs []error
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, entry := range entries {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				errs = append(errs, err)
			}
		}
		if len(entries) > 0 {
			errs = append(errs, fsdurable.SyncDir(dir))
		}
	}
	return errors.Join(errs...)
}
