package boot

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strings"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/sandboxtree"
	"github.com/discobox-ai/discobox/pkg/tarsums"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
)

// exportMountPaths are where the export mode reads each subtree it may be asked
// for: the primary volumes, not the wired targets, so what it reads is what the
// pool stores. Origins are not here: they are the pool's own and it adds them
// itself (ADR 0129 §1).
var exportMountPaths = map[string]string{
	sandboxtree.Data:    dataMountPath,
	sandboxtree.Sources: sourcesMountPath,
}

// Export is the export mode (ADR 0129 §1): it writes the named subtrees of a
// stopped sandbox's durable tree to out as a tree archive, leaving out every
// data path the image declared excludeFromExport, and returns the process exit
// code.
//
// It runs as PID 1 of a one-shot container started from the sandbox's own
// image and never starts anything else, so nothing the user runs is running
// while the tree is read. It resolves the sandbox user and the declared volumes
// exactly as Wire does -- only the sandbox can say where a %HOME% path lives
// (ADR 0033) -- but wires, chowns and writes nothing: the pool mounts the trees
// read-only.
//
// Only the archive goes to out. Everything said about it goes to the logger,
// which the pool agent reads as the reason when the mode fails.
func Export(ctx context.Context, logger *slog.Logger, subtrees []string, out io.Writer) int {
	if logger == nil {
		logger = slog.Default()
	}
	if err := export(ctx, subtrees, out); err != nil {
		logger.Error("export sandbox tree", "error", err)
		return 1
	}
	return 0
}

func export(ctx context.Context, subtrees []string, out io.Writer) error {
	for _, subtree := range subtrees {
		if _, ok := exportMountPaths[subtree]; !ok {
			return fmt.Errorf("unknown subtree %q; the export mode reads %s and %s", subtree, sandboxtree.Data, sandboxtree.Sources)
		}
	}
	skip, err := exportExclusions()
	if err != nil {
		return err
	}
	archive := tarsums.NewWriter(out)
	writer := sandboxtree.NewWriter(archive)
	for _, subtree := range subtrees {
		if err := writer.AddDir(ctx, exportMountPaths[subtree], subtree, skip); err != nil {
			return fmt.Errorf("write %s: %w", subtree, err)
		}
	}
	// SHA256SUMS is written here and nowhere else, so every early return above
	// leaves an archive the pool agent refuses.
	return archive.Close()
}

// exportExclusions is the set of archive names the image declared stay behind,
// as a skip function for sandboxtree.Writer.
//
// A sandbox whose create never wrote sandbox.json has no declared volumes, so
// nothing is excluded and its tree travels whole.
func exportExclusions() (func(string) bool, error) {
	effective, err := loadEffectiveConfig(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("load sandbox config: %w", err)
	}
	if len(effective.Volumes) == 0 {
		return nil, nil
	}
	manifest, err := manifestUser()
	if err != nil {
		return nil, fmt.Errorf("read the manifest's user: %w", err)
	}
	id, err := resolveIdentity(manifest)
	if err != nil {
		return nil, fmt.Errorf("resolve sandbox identity: %w", err)
	}
	volumes, err := loadResolvedVolumes(id, effective.Volumes)
	if err != nil {
		return nil, fmt.Errorf("resolve volumes: %w", err)
	}
	excluded := exportExcludedNames(volumes, id.uid)
	for name := range runtimeStateExportExclusions(volumes, id.uid) {
		excluded[name] = struct{}{}
	}
	for name := range captureExportExclusions(volumes, id.uid, config.CaptureRecoveryDir(effective.AgentRuntime.DatabasePath)) {
		excluded[name] = struct{}{}
	}
	if len(excluded) == 0 {
		return nil, nil
	}
	return func(name string) bool {
		_, ok := excluded[name]
		return ok
	}, nil
}

// exportExcludedNames maps each data volume declared excludeFromExport to the
// archive name of its backing directory: volumeDir, which is also where an
// overlay's upper and work directories live, relocated from the data mount to
// the data subtree. A declared path nested beneath one is covered by the skip
// of its parent, since the walk never descends into a skipped directory.
//
// The layout record (layoutRecordPath) of each of those volumes, nested ones
// included, stays behind too: it lives under .layouts rather than in the
// directory, and restored without its volume it would still pin the layout of
// a volume that now starts empty.
func exportExcludedNames(volumes []harness.ResolvedVolume, uid int) map[string]struct{} {
	excluded := map[string]struct{}{}
	archiveName := func(dataPath string) string {
		return path.Join(sandboxtree.Data, strings.TrimPrefix(dataPath, dataMountPath))
	}
	var roots []string
	for _, v := range volumes {
		if !v.ExcludeFromExport || v.Kind != harness.VolumeData {
			continue
		}
		name := archiveName(volumeDir(v, uid))
		if name == sandboxtree.Data {
			// Only a declaration of "/" names the data root itself, and
			// honoring it would export no home at all.
			continue
		}
		excluded[name] = struct{}{}
		roots = append(roots, path.Clean(v.Path))
	}
	for _, v := range volumes {
		if v.Kind != harness.VolumeData {
			continue
		}
		for _, root := range roots {
			if p := path.Clean(v.Path); p == root || strings.HasPrefix(p, root+"/") {
				excluded[archiveName(layoutRecordPath(v))] = struct{}{}
				break
			}
		}
	}
	return excluded
}

// runtimeStateExportExclusions maps each container runtime's state path that
// no volume declares to the archive names of its tree under the data root and
// its layout record. A box from before ADR 26-11-23-993 keeps both there,
// orphaned (§5): no longer declared, they are no longer excluded as a declared
// volume's, and the nested daemon's store would otherwise travel -- without
// its whiteouts, which the tree format drops. A path still declared is the
// declaration's to say.
func runtimeStateExportExclusions(volumes []harness.ResolvedVolume, uid int) map[string]struct{} {
	declared := map[string]bool{}
	for _, v := range volumes {
		declared[path.Clean(v.Path)] = true
	}
	out := map[string]struct{}{}
	for _, p := range harness.ContainerRuntimeStatePaths {
		if declared[p] {
			continue
		}
		v := harness.ResolvedVolume{Path: p, Kind: harness.VolumeData, Scope: harness.VolumeScopeUser}
		out[path.Join(sandboxtree.Data, strings.TrimPrefix(volumeDir(v, uid), dataMountPath))] = struct{}{}
		out[path.Join(sandboxtree.Data, strings.TrimPrefix(layoutRecordPath(v), dataMountPath))] = struct{}{}
	}
	return out
}

// The capture state an agent from before ADR 26-12-18-506 kept, which a box
// stopped before its agent was upgraded still holds: a previous image's
// manifest may have only /var/lib/discobox. Explicitly exclude it in every
// ancestor backing tree, including an overlay upper, as well as its dedicated
// volume when one is present.
func captureExportExclusions(volumes []harness.ResolvedVolume, uid int, privatePath string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, v := range volumes {
		if v.Kind != harness.VolumeData {
			continue
		}
		parent := path.Clean(v.Path)
		if privatePath != parent && !strings.HasPrefix(privatePath, parent+"/") {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(privatePath, parent), "/")
		base := path.Join(sandboxtree.Data, strings.TrimPrefix(volumeDir(v, uid), dataMountPath))
		out[path.Join(base, rel)] = struct{}{}
		if rel != "" {
			out[path.Join(base, "upper", rel)] = struct{}{}
		}
	}
	return out
}
