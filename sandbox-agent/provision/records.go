package provision

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// RecordsDir is where a box keeps what has been applied to it. It is on the
// root filesystem, never a declared volume, so a container recreated from an
// image or a snapshot has the records of exactly what that filesystem holds
// (ADR 26-10-16-423 §3).
const RecordsDir = "/opt/discobox/provision"

// Records is a box's store of applied steps, and of the sandbox its sandbox
// phase last ran for. Steps live under steps/<feature>/<step>.json.
type Records struct {
	Dir string
}

// StepRecord is what is kept for one applied step.
type StepRecord struct {
	Digest    string    `json:"digest"`
	AppliedAt time.Time `json:"appliedAt"`
}

func (r Records) stepPath(feature, step string) string {
	return filepath.Join(r.Dir, "steps", feature, step+".json")
}

// Step is the record of a feature's step, and whether there is one. A record
// that cannot be decoded is no record: the step is applied again.
func (r Records) Step(feature, step string) (StepRecord, bool, error) {
	data, err := os.ReadFile(r.stepPath(feature, step))
	if errors.Is(err, fs.ErrNotExist) {
		return StepRecord{}, false, nil
	}
	if err != nil {
		return StepRecord{}, false, err
	}
	record, ok := decodeStepRecord(data)
	return record, ok, nil
}

// decodeStepRecord reads a record, reporting false for one torn or empty.
func decodeStepRecord(data []byte) (StepRecord, bool) {
	var record StepRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return StepRecord{}, false
	}
	return record, record.Digest != ""
}

// RecordStep records a step as applied with digest.
func (r Records) RecordStep(feature, step string, record StepRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writeFileAtomic(r.stepPath(feature, step), append(data, '\n'), 0o644)
}

// Forget removes a step's record, so the step is applied again if it
// returns.
func (r Records) Forget(feature, step string) error {
	if err := os.Remove(r.stepPath(feature, step)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (r Records) sandboxPath() string {
	return filepath.Join(r.Dir, "sandbox")
}

// Sandbox is the sandbox the box's sandbox phase last ran for, or "" when it
// has not run here.
func (r Records) Sandbox() string {
	data, err := os.ReadFile(r.sandboxPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// RecordSandbox records that the sandbox phase ran for sandboxID.
func (r Records) RecordSandbox(sandboxID string) error {
	return writeFileAtomic(r.sandboxPath(), []byte(sandboxID+"\n"), 0o600)
}

// StepDigest keys a step: a digest of the feature it belongs to and where
// its tree is, its definition, and the content of every file it names, so
// editing a script re-applies the step that runs it and no other. The
// feature's directory is in it because a step may link what it lays from
// there: a step applied from another path is applied again, rather than
// leaving a link into a tree the store will collect.
func StepDigest(feature provisionspec.Feature, step provisionspec.Step) (string, error) {
	definition, err := json.Marshal(struct {
		APIVersion string             `json:"apiVersion"`
		Feature    string             `json:"feature"`
		Dir        string             `json:"dir"`
		Step       provisionspec.Step `json:"step"`
	}{provisionspec.APIVersion, feature.Name, feature.Dir, step})
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	writeField(hash, definition)
	for _, file := range step.Files() {
		data, err := os.ReadFile(filepath.Join(feature.Dir, filepath.FromSlash(file)))
		if err != nil {
			return "", fmt.Errorf("digest %s: %w", file, err)
		}
		writeField(hash, []byte(file))
		writeField(hash, data)
	}
	// A run step's inputs, each file under a directory by its path, in
	// lexical order, and each directory by its path alone, so a file added,
	// removed, renamed or changed changes the digest.
	if len(step.Inputs) > 0 {
		// Read within the feature's directory, so a link among the inputs
		// cannot make the digest read outside it.
		root, err := os.OpenRoot(feature.Dir)
		if err != nil {
			return "", err
		}
		defer root.Close()
		files := root.FS()
		for _, input := range step.Inputs {
			err := fs.WalkDir(files, input, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() {
					writeField(hash, []byte(path+"/"))
					return nil
				}
				data, err := fs.ReadFile(files, path)
				if err != nil {
					return err
				}
				writeField(hash, []byte(path))
				writeField(hash, data)
				return nil
			})
			if err != nil {
				return "", fmt.Errorf("digest %s: %w", input, err)
			}
		}
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

// writeField writes a length-prefixed field, so no two sequences of fields
// hash alike.
func writeField(w interface{ Write([]byte) (int, error) }, data []byte) {
	_, _ = fmt.Fprintf(w, "%d:", len(data))
	_, _ = w.Write(data)
}

// writeFileAtomic replaces path with data at mode, making its directory if
// need be, so a reader never sees it torn and a crash leaves the old content
// or the new.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsdurable.WriteFile(path, data, mode)
}

// runPath is the box's run counter (ADR 26-11-25-752 §2), beside the step
// records so it outlives a restart and a reboot as they do.
func (r Records) runPath() string { return filepath.Join(r.Dir, "run") }

// Run is the number of the box's latest provisioning run, 0 before its
// first.
func (r Records) Run() int {
	data, err := os.ReadFile(r.runPath())
	if err != nil {
		return 0
	}
	run, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || run < 0 {
		return 0
	}
	return run
}

func (r Records) wiredPath() string { return filepath.Join(r.Dir, "run-wired") }

// markWired records that run is the wiring of boot, which that boot's
// provisioning goes on in (ADR 26-11-25-752 §2: one run a boot). A boot that
// cannot be named records nothing, and its provisioning takes a run of its
// own.
func (r Records) markWired(boot string, run int) error {
	if r.Dir == "" || boot == "" {
		return nil
	}
	return writeFileAtomic(r.wiredPath(), []byte(boot+" "+strconv.Itoa(run)+"\n"), 0o644)
}

// takeWired reports whether the latest run is boot's wiring, and forgets it:
// the boot's provisioning goes on in it once. A mark whose run is no longer
// the latest is stale — a reprovision took a number since, or the pass that
// would have taken it failed before it began — and says nothing.
func (r Records) takeWired(boot string) bool {
	if r.Dir == "" || boot == "" {
		return false
	}
	data, err := os.ReadFile(r.wiredPath())
	if err != nil {
		return false
	}
	_ = os.Remove(r.wiredPath())
	marked, run, ok := strings.Cut(strings.TrimSpace(string(data)), " ")
	return ok && marked == boot && run == strconv.Itoa(r.Run())
}

// NextRun takes the next run's number and records it.
func (r Records) NextRun() (int, error) {
	if r.Dir == "" {
		return 0, errors.New("no records directory")
	}
	run := r.Run() + 1
	if err := writeFileAtomic(r.runPath(), []byte(strconv.Itoa(run)+"\n"), 0o644); err != nil {
		return 0, err
	}
	return run, nil
}
