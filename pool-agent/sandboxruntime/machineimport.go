package sandboxruntime

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxtree"
	"github.com/discobox-ai/discobox/pool-agent/provisioner"
)

// A container's tree imported onto a machine pool (ADR 26-12-08-382). The
// restore is the one both runtimes share (ImportTree): `origins` lands where
// the pool serves a machine's origins from, and `data` and `sources` are
// staged under the sandbox's tree, since they belong inside a machine and the
// machine does not exist yet. The create's first placement in an instance
// copies them into the guest's data root, after the agent already on the
// disk is stopped and before `discobox-provision apply` wires the machine, so
// the wiring runs over a data root that already holds the box. They are
// removed from the pool once that instance's agent has answered
// (settleImportedTree): from then on they are the machine's.

// machineDataRoot is a machine's data root in its guest, relative to the
// guest's root, as a placement's tree names it.
var machineDataRoot = strings.TrimPrefix(path.Dir(sandboxconfig.MachineDataWiredFile), "/")

// importedTreeStaged reports whether the pool holds an imported tree's `data`
// or `sources` for the sandbox that no instance's agent has answered on yet.
func (r *MachineSandboxRuntime) importedTreeStaged(sandboxID string) (bool, error) {
	for _, dir := range []string{r.sandboxDataRootPath(sandboxID), r.sandboxSourcesRoot(sandboxID)} {
		if _, err := os.Lstat(dir); err == nil {
			return true, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// placeImportedTree copies the sandbox's staged tree into inst's guest, laid
// out as a machine keeps it (§3): `data/<p>` at the data root's `<p>`, and
// each source the create names at its target's directory there
// (sandboxconfig.MachineSourceDir), with the record that says it was moved in
// (sandboxconfig.MachineSourceRecord), so the wiring binds it rather than
// moving what the machine had at the target over it. A source the create does
// not name is not placed; one the tree lacks is delivered as any create's is.
// The tree wins, wired as §3 says: a source, and a path the tree records as a
// bind, hides what the machine has there, as a new root's does; a path it
// records as an overlay keeps the container's upper over the machine's
// files; and the working root sets the machine's own entries aside.
//
// Each entry keeps the numeric ids the tree states (§5), which Place gives
// back after the guest's copy: the box's account is the one its spec names on
// either kind of box, so those ids are already the account's, and nothing is
// re-owned to another. It places nothing where the pool has nothing staged,
// or where inst has had the tree already.
func (r *MachineSandboxRuntime) placeImportedTree(ctx context.Context, sandboxID string, inst machine.Instance, guest machine.Guest, record machineRecord) error {
	staged, err := r.importedTreeStaged(sandboxID)
	if err != nil || !staged || record.TreePlaced == inst.ID {
		return err
	}
	sources, err := r.importedSources(sandboxID, record.Bootstrap.Runtime.Sources)
	if err != nil {
		return fmt.Errorf("place sandbox %s's imported tree: %w", sandboxID, err)
	}
	slog.InfoContext(ctx, "placing an imported sandbox's tree in its machine", "sandboxId", sandboxID, "instance", inst.ID)
	reader, writer := io.Pipe()
	written := make(chan struct{})
	go func() {
		defer close(written)
		writer.CloseWithError(r.writeImportedTree(ctx, writer, sandboxID, sources))
	}()
	// The owners' paths are kept beside the staged tree, on the pool's disk,
	// and go with it.
	err = provisioner.Place(ctx, guest, "/", reader, r.sandboxRoot(sandboxID))
	reader.Close()
	<-written
	if err != nil {
		return fmt.Errorf("place sandbox %s's imported tree: %w", sandboxID, err)
	}
	// On the guest's disk before anything can stop the machine: a restart
	// the wiring asks for, forced, would otherwise lose a copy that no later
	// placement in this instance makes again, and settleImportedTree removes
	// the pool's copy once an agent answers, whatever reached the disk.
	stderr := &tailBuffer{limit: stopAgentStderrLimit}
	code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: guestSync}, nil, io.Discard, stderr)
	switch {
	case err != nil:
		return fmt.Errorf("flush sandbox %s's imported tree to its machine's disk: %w", sandboxID, err)
	case code != 0:
		return fmt.Errorf("flush sandbox %s's imported tree to its machine's disk: exit %d: %s", sandboxID, code, stderr.message())
	}
	return nil
}

// guestSync flushes a guest's filesystems to its disks.
var guestSync = []string{"/bin/sh", "-c", "sync"}

// importedSources is the sources of the create that the staged tree holds a
// checkout of. One whose directory on the data root would be reached through
// a link the tree's own `data` holds is refused: the guest's copy, as root,
// would follow it out of the data root.
func (r *MachineSandboxRuntime) importedSources(sandboxID string, sources []sandboxconfig.Source) ([]sandboxconfig.Source, error) {
	data := r.sandboxDataRootPath(sandboxID)
	if err := refuseLinkIn(data, sandboxconfig.DataLayoutsDir); err != nil {
		return nil, err
	}
	var held []sandboxconfig.Source
	for _, source := range sources {
		if _, err := os.Lstat(r.sandboxSourcePath(sandboxID, source.Slug)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		if err := refuseLinkIn(data, sandboxconfig.MachineSourceDir(source.Target)); err != nil {
			return nil, fmt.Errorf("source %s: %w", source.Slug, err)
		}
		held = append(held, source)
	}
	return held, nil
}

// refuseLinkIn refuses rel, a slash-separated path under root, when any of
// its components is a symbolic link under root. A component that is not
// there ends the walk: nothing below it is either.
func refuseLinkIn(root, rel string) error {
	at := root
	for _, part := range strings.Split(rel, "/") {
		if part == "" {
			continue
		}
		at = filepath.Join(at, part)
		info, err := os.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("the imported tree's data holds a link at %s, where the machine keeps %s", strings.TrimPrefix(at, root+string(filepath.Separator)), rel)
		}
	}
	return nil
}

// writeImportedTree writes the tar placeImportedTree copies: the staged
// `data`'s entries under the data root, never the root itself, whose mode and
// owner are the machine's own; then each source's checkout and its record.
func (r *MachineSandboxRuntime) writeImportedTree(ctx context.Context, w io.Writer, sandboxID string, sources []sandboxconfig.Source) error {
	archive := tar.NewWriter(w)
	tree := sandboxtree.NewWriter(archive)
	data := r.sandboxDataRootPath(sandboxID)
	entries, err := os.ReadDir(data)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if err := tree.AddDir(ctx, filepath.Join(data, entry.Name()), path.Join(machineDataRoot, entry.Name()), nil); err != nil {
			return err
		}
	}
	if len(sources) > 0 {
		layouts := path.Join(machineDataRoot, sandboxconfig.DataLayoutsDir) + "/"
		if err := archive.WriteHeader(&tar.Header{Name: layouts, Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Now()}); err != nil {
			return err
		}
	}
	for _, source := range sources {
		if err := tree.AddDir(ctx, r.sandboxSourcePath(sandboxID, source.Slug), path.Join(machineDataRoot, sandboxconfig.MachineSourceDir(source.Target)), nil); err != nil {
			return err
		}
		record := path.Join(machineDataRoot, sandboxconfig.MachineSourceRecord(source.Target))
		if err := archive.WriteHeader(&tar.Header{Name: record, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(sandboxconfig.LayoutBind)), ModTime: time.Now()}); err != nil {
			return err
		}
		if _, err := io.WriteString(archive, sandboxconfig.LayoutBind); err != nil {
			return err
		}
	}
	return archive.Close()
}

// settleImportedTree records that inst holds the sandbox's imported tree,
// once its agent has answered on it, and then removes the staged copy: the
// box's data is its machine's from here, kept and lost on the same terms as
// any machine box's. A failure leaves the copy staged, and the next start
// settles it; nothing places it again in this instance. The caller holds
// the sandbox's power lock.
func (r *MachineSandboxRuntime) settleImportedTree(sandboxID, instance string) error {
	staged, err := r.importedTreeStaged(sandboxID)
	if err != nil || !staged {
		return err
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoContainer
	}
	if record.TreePlaced != instance {
		record.TreePlaced = instance
		if err := r.writeMachineRecord(sandboxID, record); err != nil {
			return err
		}
	}
	for _, dir := range []string{r.sandboxDataRootPath(sandboxID), r.sandboxSourcesRoot(sandboxID)} {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}
