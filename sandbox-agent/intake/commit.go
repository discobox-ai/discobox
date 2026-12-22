package intake

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/sandbox-agent/sharedfile"
)

// op is one file a document replaces or removes.
type op struct {
	path   string
	data   []byte
	mode   fs.FileMode
	remove bool
	// dirMode is the mode for a parent directory the write has to create;
	// zero is 0755.
	dirMode fs.FileMode
	// owner, when set, is who the written file belongs to rather than the
	// agent: a key only the box's user may read.
	owner *FileOwner

	// staged holds data beside path until it is put in place.
	staged *fsdurable.File
	// prior is what path held before, to put back if a later op fails.
	prior *fs.FileMode
	held  []byte
}

// run applies ops as one change: stage every write, then replace the targets
// in order, then, if any replacement fails, restore every target replaced
// before it.
//
// Staging is where nearly everything that can go wrong does — a directory that
// cannot be made, a full or read-only filesystem — and it touches no target. A
// rename in the same directory is what is left, and it is the step undone.
//
// The last tail ops say the change took — the kept state file, the readiness
// marker — and activate is called with every op before them once those are in
// place and before the tail is: whatever reads the new files is started before
// the change is recorded or anything waiting on the marker runs. An activation
// that fails leaves the body in place and the tail out — the files are the
// document's, and what reads them is not up — and returns its error. A tail op
// that then fails to go in rolls everything back like any other replacement,
// and activate is called again so what it started reads what is there once
// more.
func run(ops []op, tail int, activate func(done []op) error) error {
	defer discardStaged(ops)
	if err := stageAll(ops); err != nil {
		return err
	}
	body := ops[:len(ops)-tail]
	if err := replaceAll(body); err != nil {
		return err
	}
	if err := activate(body); err != nil {
		return err
	}
	if err := replaceAll(ops[len(body):]); err != nil {
		restoreErr := restoreAll(body)
		return errors.Join(err, restoreErr, activate(body))
	}
	return nil
}

func stageAll(ops []op) error {
	for i := range ops {
		if err := ops[i].stage(); err != nil {
			return err
		}
	}
	return nil
}

// discardStaged removes every staged file that was not put in place.
func discardStaged(ops []op) {
	for i := range ops {
		if ops[i].staged != nil {
			_ = ops[i].staged.Discard()
		}
	}
}

func replaceAll(ops []op) error {
	for i := range ops {
		if err := ops[i].replace(); err != nil {
			return errors.Join(err, restoreAll(ops[:i]))
		}
	}
	return nil
}

// restoreAll puts back what every op in done replaced, last first.
func restoreAll(done []op) error {
	var errs []error
	for j := len(done) - 1; j >= 0; j-- {
		if err := done[j].restore(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// stage records what path holds now and, for a write, writes data to a
// temporary file beside it.
func (o *op) stage() error {
	switch held, err := os.ReadFile(o.path); {
	case err == nil:
		info, statErr := os.Stat(o.path)
		if statErr != nil {
			return statErr
		}
		mode := info.Mode().Perm()
		o.prior, o.held = &mode, held
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("read %s: %w", o.path, err)
	}
	if o.remove {
		return nil
	}
	dirMode := o.dirMode
	if dirMode == 0 {
		dirMode = 0o755
	}
	dir := filepath.Dir(o.path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	staged, err := fsdurable.Create(o.path, 0o600)
	if err != nil {
		return fmt.Errorf("stage %s: %w", o.path, err)
	}
	o.staged = staged
	// Chmod rather than relying on the umask, so a public file is public
	// whatever the agent's umask is; and synced here, so a full disk fails
	// the stage rather than a replacement.
	if _, err = staged.Write(o.data); err == nil {
		err = staged.Chmod(o.mode)
	}
	if err == nil && o.owner != nil {
		err = staged.Chown(o.owner.UID, o.owner.GID)
	}
	if err == nil {
		err = staged.Sync()
	}
	if err != nil {
		return fmt.Errorf("stage %s: %w", o.path, err)
	}
	return nil
}

// replace puts the staged file in place, or removes the target. A reader
// such as secretswatch may hold the target mid-read, which on Windows refuses
// the rename or remove for a moment: sharedfile.Retry waits that out rather
// than failing the delivery. A Commit that failed at its rename can be
// called again.
func (o *op) replace() error {
	if o.remove {
		if err := sharedfile.Retry(func() error { return fsdurable.Remove(o.path) }, 0); err != nil {
			return fmt.Errorf("remove %s: %w", o.path, err)
		}
		return nil
	}
	if err := sharedfile.Retry(o.staged.Commit, 0); err != nil {
		return fmt.Errorf("replace %s: %w", o.path, err)
	}
	return nil
}

// restore puts back what stage found at path, waiting out a reader as
// replace does.
func (o *op) restore() error {
	if o.prior == nil {
		if err := sharedfile.Retry(func() error { return fsdurable.Remove(o.path) }, 0); err != nil {
			return fmt.Errorf("restore %s: %w", o.path, err)
		}
		return nil
	}
	if err := sharedfile.Retry(func() error { return fsdurable.WriteFile(o.path, o.held, *o.prior) }, 0); err != nil {
		return fmt.Errorf("restore %s: %w", o.path, err)
	}
	if o.owner != nil {
		if err := os.Chown(o.path, o.owner.UID, o.owner.GID); err != nil {
			return fmt.Errorf("restore %s: %w", o.path, err)
		}
	}
	return nil
}
