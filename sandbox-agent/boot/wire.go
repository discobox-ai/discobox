package boot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
)

// wireConfig rebinds the config volume onto /etc/discobox so the running
// sandbox-agent, proxy bridge, and manifest live at their documented paths.
// The bind is writable: the runtime-config intake writes the proxy material
// and the readiness marker there (ADR 0126 §3). sandbox.json beside them is the
// static bootstrap, which nothing rewrites once the sandbox boots
// (ADR 26-10-08-127 §1).
func (b *booter) wireConfig() error {
	if !dirExists(configMountPath) {
		// No config volume: nothing for the pool agent to have bound.
		return nil
	}
	if err := os.MkdirAll(etcDiscobox, 0o755); err != nil {
		return err
	}
	return recursiveBindMount(configMountPath, etcDiscobox)
}

// wireSecrets rebinds the secrets volume onto /run/discobox/secrets so the
// running sandbox-agent finds the resolved-secrets file at its documented
// path. A Docker bind straight onto that path would be shadowed by the tmpfs
// systemd mounts over /run as it starts; Wire runs as one of its units, after
// that tmpfs is up. The bind is writable, because the runtime-config intake is
// what writes the file (ADR 0126 §3); the pool never does.
func wireSecrets() error {
	if !dirExists(secretsMountPath) {
		// No secrets volume: a pool that mounts none.
		return nil
	}
	if err := os.MkdirAll(runSecrets, 0o755); err != nil {
		return err
	}
	return recursiveBindMount(secretsMountPath, runSecrets)
}

// wireVolumes wires every image-declared data/cache path from its backing
// primary volume onto its target.
//
// id is the identity this sandbox runs as, which decides the cache partition of
// every path that did not declare itself shared (ADR 0094, cache partition).
// It is the resolved
// uid rather than the volume's declared owner: what makes sharing a cache
// directory safe is who ends up writing in it, which is a claim the image makes
// in its scope rather than something derivable from who owns the mountpoint.
func (b *booter) wireVolumes(volumes []harness.ResolvedVolume, id identity, mode wireMode) error {
	if mode == wireMachineStarted && !machineDataVolume() {
		// Roots on the machine's disk, at the agent's start: its services
		// are running on the paths, and nothing is mounted under them.
		return nil
	}
	sortVolumesByDepth(volumes)
	for _, v := range volumes {
		if err := b.wireVolume(v, id, mode); err != nil {
			return fmt.Errorf("wire volume %s: %w", v.Path, err)
		}
	}
	return nil
}

func (b *booter) wireVolume(v harness.ResolvedVolume, id identity, mode wireMode) error {
	dir := volumeDir(v, id.uid)
	// A path nested in home -- ~/go/pkg/mod -- invents ~/go and ~/go/pkg on
	// home's own volume, and applyOwnership below speaks only for the
	// mountpoint, so those are given to the user as they are made. Nothing
	// walks home afterwards to fix them up (#234).
	if err := mkdirAllOwned(v.Path, id.home, id.uid, id.gid); err != nil {
		return err
	}
	var layout volumeLayout
	if mode == wireMachine {
		// A machine's path is bound at a boot, with what the machine had
		// there moved in first (ADR 26-11-02-023 §2). At the agent's start
		// (wireMachineStarted) nothing is moved, and the layout is decided
		// below, as before that ADR.
		var err error
		if layout, err = b.moveIn(v.Path, dir, layoutRecordPath(v)); err != nil {
			return err
		}
	} else {
		nonEmpty, err := dirNonEmpty(v.Path)
		if err != nil {
			return err
		}
		if layout, err = decideLayout(v.Kind, dir, layoutRecordPath(v), nonEmpty); err != nil {
			return err
		}
	}
	if layout == layoutOverlay {
		upper, work := overlayDirs(dir)
		for _, d := range []string{upper, work} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				return err
			}
		}
		// ADR 0107 §3. overlayfs reports the *upperdir's* ownership and mode
		// for the merged root, not the lower's. A freshly created upper is
		// root:root 0755, so without this every overlayed path would present
		// as root:root 0755 however the image built it -- and applyOwnership
		// below only speaks when the declaration states uid/gid/mode, which a
		// path that is already correct in the image has no reason to do.
		//
		// The visible half is writes at the top level of the path. Anything
		// below it inherits the lower directory's own attributes on copy-up and
		// is unaffected, which is what makes this fail in a confusing way: a
		// group-writable tree accepts writes everywhere except its own root.
		if err := adoptDirIdentity(v.Path, upper); err != nil {
			return err
		}
		if err := overlayMount(v.Path, v.Path, upper, work); err != nil {
			return err
		}
		b.mounted.add(v.Path, dir)
		return applyOwnership(v.Path, v)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := b.bind(dir, v.Path); err != nil {
		return err
	}
	b.mounted.add(v.Path, dir)
	return applyOwnership(v.Path, v)
}

// adoptDirIdentity gives dst the ownership and permission bits of src, so an
// overlay's upperdir presents the merged root the way the image's own directory
// did. Permission bits include setuid/setgid/sticky: a setgid directory is
// exactly how an image hands a tree to a group rather than to a uid it cannot
// know yet, and dropping that bit would defeat it.
func adoptDirIdentity(src, dst string) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	uid, gid, ok := fileOwner(fi)
	if !ok {
		// No ownership to copy on this platform; the mode still carries.
		return os.Chmod(dst, dirPermissions(fi))
	}
	if err := os.Chown(dst, uid, gid); err != nil {
		return fmt.Errorf("chown overlay upperdir %s: %w", dst, err)
	}
	// Chmod last: chown(2) clears setuid/setgid on some filesystems.
	if err := os.Chmod(dst, dirPermissions(fi)); err != nil {
		return fmt.Errorf("chmod overlay upperdir %s: %w", dst, err)
	}
	return nil
}

// dirPermissions is fi's permission bits plus the setuid/setgid/sticky bits,
// in the form os.Chmod understands.
func dirPermissions(fi os.FileInfo) os.FileMode {
	return fi.Mode().Perm() | (fi.Mode() & (os.ModeSetuid | os.ModeSetgid | os.ModeSticky))
}

func applyOwnership(target string, v harness.ResolvedVolume) error {
	if v.Mode != nil {
		if err := os.Chmod(target, *v.Mode); err != nil {
			return fmt.Errorf("chmod %s: %w", target, err)
		}
	}
	if v.UID != nil || v.GID != nil {
		uid, gid := -1, -1
		if v.UID != nil {
			uid = *v.UID
		}
		if v.GID != nil {
			gid = *v.GID
		}
		if err := os.Chown(target, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", target, err)
		}
	}
	return nil
}

// seedWorkingRoot creates the directory the sandbox works in and gives it to
// the sandbox user.
//
// Nothing else here reaches it. The image ships it (`mkdir -p /workspace` in a
// Dockerfile) root-owned, because the sandbox user does not exist until
// ensureUser above creates it, and wireSources chowns only the targets it
// binds -- which are directories *under* the working root, or somewhere else
// entirely when a source keeps its host path. So a sandbox created with
// --no-source, which has no source to bind at all, worked in a root-owned
// directory it could not write in.
//
// Only the directory itself, not a walk of it: everything under it is either a
// directory wireSources created and gave away with it (mkdirAllOwned), a source
// with the ownership wireSources gave it, or work the sandbox user made and
// already owns. Recursing into a checkout is a cost boot never pays.
//
// A working root inside home invents the directories between home and it, and
// those go to the user as well: nothing walks home to fix them up afterwards.
//
// Before wireVolumes and wireSources, so that a declared volume or a source
// bound onto the working root itself -- which is the primary source's default
// target -- states the ownership and this does not overwrite it.
func (b *booter) seedWorkingRoot(root string, id identity) error {
	if err := mkdirAllOwned(root, id.home, id.uid, id.gid); err != nil {
		return err
	}
	return os.Chown(root, id.uid, id.gid)
}

// wireSources bind-mounts each pool-agent-materialized source from
// /.discobox/sources/<slug> onto its manifest target, owned by the sandbox user.
//
// Ownership comes from the manifest only when the pool agent actually knew it;
// otherwise it comes from id, the identity this flow just resolved. The pool
// agent cannot resolve a sandbox's account (ADR 0025 §4), so when the manifest
// named no user there is nothing for it to publish -- which is why those
// fields are optional rather than plain ints. Absent arriving as 0 would make
// this chown hand the primary source tree to root, in precisely the case where
// the sandbox is least likely to be running as root (ADR 0033 §5).
func (b *booter) wireSources(sources []sandboxconfig.Source, id identity) error {
	for _, s := range sources {
		src := filepath.Join(sourcesMountPath, s.Slug)
		if _, err := os.Stat(src); err != nil {
			if os.IsNotExist(err) {
				// Nothing to bind. The pool agent prepares a push-delivered
				// source's directory before the container exists even though it
				// parks empty until the push lands, precisely so this is not
				// the parked case: the resume that fills it does not rebuild
				// the container, so a bind skipped here is never made at all.
				continue
			}
			return err
		}
		uid, gid := sourceOwner(s, id)
		if err := mkdirAllOwned(s.Target, "/", uid, gid); err != nil {
			return fmt.Errorf("create source target %s: %w", s.Target, err)
		}
		if err := bindMount(src, s.Target, false); err != nil {
			return fmt.Errorf("wire source %s: %w", s.Slug, err)
		}
		// Not redundant with mkdirAllOwned, which speaks only for a mountpoint
		// it created and only for the inode underneath: this one lands on the
		// root of the tree now mounted over it, which is the source itself.
		if err := os.Chown(s.Target, uid, gid); err != nil {
			return fmt.Errorf("chown source %s: %w", s.Target, err)
		}
	}
	return nil
}

// wireMachineSources bind-mounts each source's target from the machine's own
// data root, where its tree is kept as the root keeps a declared path's
// (machineSourceDir), owned as wireSources owns a container's. The sandbox
// clones into it through the intake, and a data volume keeps it apart from
// the root where the data root is one. At the agent's start (wireMachineStarted) nothing
// the target holds is moved, and roots on the machine's disk bind nothing:
// the target is made where it is, for the intake to clone into.
func (b *booter) wireMachineSources(sources []sandboxconfig.Source, id identity, mode wireMode) error {
	onDisk := mode == wireMachineStarted && !machineDataVolume()
	// Parents first, as the volumes go: a target nested in another's is then
	// the outer one's own directory, already on the data root, and moves
	// nothing (moveIn).
	sources = slices.Clone(sources)
	slices.SortStableFunc(sources, func(a, b sandboxconfig.Source) int {
		return pathDepth(a.Target) - pathDepth(b.Target)
	})
	for _, s := range sources {
		uid, gid := sourceOwner(s, id)
		if onDisk {
			if err := mkdirAllOwned(s.Target, "/", uid, gid); err != nil {
				return fmt.Errorf("create source target %s: %w", s.Target, err)
			}
			continue
		}
		src := machineSourceDir(s.Target)
		if err := mkdirAllOwned(src, dataMountPath, uid, gid); err != nil {
			return fmt.Errorf("create source %s on the data root: %w", s.Slug, err)
		}
		if err := mkdirAllOwned(s.Target, "/", uid, gid); err != nil {
			return fmt.Errorf("create source target %s: %w", s.Target, err)
		}
		// A checkout the machine already has at the target -- one cloned
		// onto its disk before its sources were mounted -- is moved in at a
		// boot rather than hidden under the bind.
		if mode == wireMachine {
			if _, err := b.moveIn(s.Target, src, sourceRecordPath(s.Target)); err != nil {
				return fmt.Errorf("source %s: %w", s.Slug, err)
			}
		}
		if err := b.bind(src, s.Target); err != nil {
			return fmt.Errorf("wire source %s: %w", s.Slug, err)
		}
		b.mounted.add(s.Target, src)
		if err := os.Chown(s.Target, uid, gid); err != nil {
			return fmt.Errorf("chown source %s: %w", s.Target, err)
		}
	}
	return nil
}

// machineSourceDir is where a machine's data volume keeps the source whose
// target is target: at the target's own path under the volume, as the volume
// keeps a declared data path (volumeDir), which is where the pool places an
// imported source's tree too (sandboxconfig.MachineSourceDir).
func machineSourceDir(target string) string {
	return path.Join(dataMountPath, sandboxconfig.MachineSourceDir(target))
}

// sourceRecordPath is where the data root records that a source's target was
// moved in (moveIn), beside the declared volumes' layouts and apart from
// them, since a source's target may be a declared path too. The pool writes
// it for a source whose tree it placed there (sandboxconfig.MachineSourceRecord).
func sourceRecordPath(target string) string {
	return path.Join(dataMountPath, sandboxconfig.MachineSourceRecord(target))
}

// moveIn readies a machine's path to be bound from volDir, its directory on the
// machine's data or cache root, and says how it is mounted. A layout already
// recorded for it is kept: a data-volume machine wired before ADR 26-11-02-023
// keeps an overlay it chose then, and a container's tree its pool placed on
// the data root keeps the layouts it recorded, an overlay among them, and the
// bind the pool records for each source it placed (ADR 26-12-08-382 §3), so
// what the machine has at such a path is hidden under the tree. Otherwise everything the machine already
// has at target is moved into volDir, an entry at a time (a rename, or a copy
// across filesystems that a cut short boot finishes, finishCopy), so a boot
// cut short leaves the rest for the next one;
// a name volDir already has is refused rather than overwritten; and the
// layout is recorded as a bind only once all of it has moved. A machine's disk
// is its own, so there is no lower layer to keep, and Docker's overlay2 and
// containerd's snapshotter refuse a data root on overlayfs (§2).
//
// A target that is volDir already -- a path inside another volume's
// directory, reached through that volume's bind -- has nothing to move.
//
// A path an older agent bound without a record has one by now
// (adoptLegacyLayouts), so a path with none here was never mounted.
func (b *booter) moveIn(target, volDir, record string) (volumeLayout, error) {
	layout, ok, err := readLayout(record)
	if err != nil || ok {
		return layout, err
	}
	if err := os.MkdirAll(volDir, 0o755); err != nil {
		return "", err
	}
	same, err := sameDir(target, volDir)
	if err != nil {
		return "", err
	}
	if !same {
		if err := adoptDirIdentity(target, volDir); err != nil {
			return "", err
		}
		entries, err := os.ReadDir(target)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			name := entry.Name()
			if moving, ok := strings.CutPrefix(name, movingPrefix); ok {
				// A copy a boot was cut short in.
				if err := b.finishCopy(target, volDir, moving); err != nil {
					return "", err
				}
				continue
			}
			from, to := filepath.Join(target, name), filepath.Join(volDir, name)
			if _, err := os.Lstat(to); err == nil {
				return "", fmt.Errorf("move %s into its volume: %s is there already", from, to)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
			err := os.Rename(from, to)
			if errors.Is(err, syscall.EXDEV) {
				// Across filesystems -- a data-volume machine's -- a move is
				// a copy, which a boot can be cut short in: the entry is set
				// aside under a name of its own first, so every state a cut
				// leaves says how far it got (finishCopy).
				if err = os.Rename(from, filepath.Join(target, movingPrefix+name)); err == nil {
					err = b.finishCopy(target, volDir, name)
				}
			}
			if err != nil {
				return "", fmt.Errorf("move %s into its volume: %w", from, err)
			}
		}
	}
	if err := writeLayout(record, layoutBind); err != nil {
		return "", err
	}
	return layoutBind, nil
}

// adoptedFile, in the data root's layout records, says every path mounted
// from that root has a record: written once a boot's wiring by this agent
// is whole, and once an older agent's unrecorded paths are adopted
// (adoptLegacyLayouts). A name no record has: theirs are escaped paths.
const adoptedFile = ".adopted"

func adoptedPath() string { return path.Join(dataMountPath, layoutsDir, adoptedFile) }

// adoptLegacyLayouts records, once, the paths a data volume's older agent
// bound without a layout record, before anything is moved. An agent from
// before ADR 26-11-02-023 bound a cache path and a source from the volume at
// every boot and recorded nothing (decideLayout, wireMachineSources), so
// moveIn would take such a path for one never mounted and move the stale
// disk under its old bind into the live volume directory, or refuse a name
// both hold and, through the drop-in, power the machine off at every boot.
// It runs only on a volume an agent wired for this sandbox
// (MachineDataWiredFile names it) and no agent marked adopted
// (adoptedFile): a volume this agent wired from the start never runs it, so
// a path newly declared there is moved in as any first mount is. A path is
// adopted only where its volume directory is already there, which is what
// the older agent's bind left; a new path's is not, and nothing moves before
// the marker is written, so a cut-short adoption is simply run again.
func adoptLegacyLayouts(sandboxID string, volumes []harness.ResolvedVolume, sources []sandboxconfig.Source, uid int) error {
	if !machineDataVolume() || fileExists(adoptedPath()) || !dataWiredFor(machineDataWiredFile, sandboxID) {
		return nil
	}
	for _, v := range volumes {
		// The older agent recorded every data path's layout (decideLayout).
		if v.Kind == harness.VolumeData {
			continue
		}
		if err := recordBoundIfThere(layoutRecordPath(v), volumeDir(v, uid)); err != nil {
			return err
		}
	}
	for _, s := range sources {
		if err := recordBoundIfThere(sourceRecordPath(s.Target), machineSourceDir(s.Target)); err != nil {
			return err
		}
	}
	return markAdopted()
}

// recordBoundIfThere records a bind for a path with no record whose volume
// directory is there.
func recordBoundIfThere(record, volDir string) error {
	if _, ok, err := readLayout(record); err != nil || ok {
		return err
	}
	if !dirExists(volDir) {
		return nil
	}
	return writeLayout(record, layoutBind)
}

// markAdopted writes adoptedFile durably, as every record is (writeRecord):
// a marker lost to a power cut after a move of this agent's own began would
// let the next boot adopt that path's half-filled directory and hide the
// rest of the disk under its bind.
func markAdopted() error {
	return writeRecord(adoptedPath(), "")
}

// movingPrefix names an entry moveIn is copying across filesystems: set aside
// in its path under it, and copied into its volume under it before the copy
// is renamed to the entry's own name.
const movingPrefix = ".discobox-moving-"

// finishCopy copies the entry name, set aside in target, into volDir: to a
// name of its own there, renamed to name once whole, and only then is the
// aside removed. A boot cut short before the rename leaves an aside and maybe
// part of a copy, which is copied again; one cut short after it leaves the
// aside alone beside a whole copy, which is removed.
func (b *booter) finishCopy(target, volDir, name string) error {
	aside, partial, to := filepath.Join(target, movingPrefix+name), filepath.Join(volDir, movingPrefix+name), filepath.Join(volDir, name)
	if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
		if err := os.RemoveAll(partial); err != nil {
			return err
		}
		if err := b.run("cp", "-a", "--no-target-directory", "--", aside, partial); err != nil {
			return fmt.Errorf("copy %s into its volume: %w", aside, err)
		}
		if err := os.Rename(partial, to); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return os.RemoveAll(aside)
}

// sameDir reports whether a and b are one directory.
func sameDir(a, b string) (bool, error) {
	ai, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(ai, bi), nil
}

// loadEffectiveConfig reads the sandbox's effective config from the bootstrap
// at path. In a container that is manifestPath, the config volume's copy,
// because /etc/discobox is not populated until wireConfig runs. Both sources
// and volumes are present in this one read (ADR 0012 §6) — there is no
// separate image-baked file to read before the bind, unlike the old
// image.json.
func loadEffectiveConfig(path string) (sandboxconfig.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return sandboxconfig.Config{}, nil
		}
		return sandboxconfig.Config{}, fmt.Errorf("read manifest %s: %w", path, err)
	}
	var effective sandboxconfig.Config
	if err := json.Unmarshal(data, &effective); err != nil {
		return sandboxconfig.Config{}, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	return effective, nil
}

func loadResolvedVolumes(id identity, volumes []harness.Volume) ([]harness.ResolvedVolume, error) {
	return harness.ResolveVolumes(sandboxPaths, volumes, harness.VolumeRuntime{Home: id.home, UID: id.uid, GID: id.gid})
}

// mkdirAllOwned creates dir, giving the components it had to create at or below
// under to uid:gid and leaving the ownership of anything that already existed,
// or that it created above under, alone.
//
// The distinction is between a directory the image shipped -- whose ownership
// is the image's statement and not boot's to overwrite -- and one boot invented
// on the way to a mountpoint. A source target of /workspace/repos/api names an
// intermediate directory nothing else in the sandbox describes: created as root
// here, it is the failure seedWorkingRoot fixes for the working root, one level
// down, and for a target outside the working root (/srv/code/api) nothing would
// ever chown it. Source destinations are free-form, so this is reachable
// without an unusual image.
//
// under is "/" for a source, whose whole invented path is the user's. A
// declared volume or the working root passes the user's home: what it invents
// there is the user's, and anything above it (/home, /var/lib) stays root's.
//
// This is how boot owns what it creates without walking anything afterwards:
// the ownership is decided as each directory is made, so nothing has to
// rediscover later which directories those were (#234).
func mkdirAllOwned(dir, under string, uid, gid int) error {
	created, err := missingDirs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, p := range created {
		if !within(under, p) {
			continue
		}
		if err := os.Chown(p, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", p, err)
		}
	}
	return nil
}

// missingDirs is dir and each of its ancestors that does not exist yet, deepest
// first. It is read before the mkdir rather than derived from it because
// os.MkdirAll does not report what it created, and "did this path exist before
// boot ran" is the whole question.
func missingDirs(dir string) ([]string, error) {
	var missing []string
	for p := filepath.Clean(dir); ; {
		if _, err := os.Lstat(p); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		missing = append(missing, p)
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return missing, nil
}

// within reports whether p is dir or lies below it.
func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// sourceOwner decides who owns a wired source: the manifest's ids when the pool
// agent actually knew them, and otherwise the identity boot resolved.
//
// It is separate from wireSources because this is the whole of the decision and
// none of it needs a privileged syscall to exercise. The bug it replaces was
// never in the chown -- it was in an absent id arriving as 0 with no way to
// tell it from a deliberate root, which is a question about values rather than
// about mounting.
func sourceOwner(s sandboxconfig.Source, id identity) (uid, gid int) {
	uid, gid = id.uid, id.gid
	if s.UID != nil {
		uid = int(*s.UID)
	}
	if s.GID != nil {
		gid = int(*s.GID)
	}
	return uid, gid
}
