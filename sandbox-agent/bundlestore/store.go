// Package bundlestore is the box's content store (ADR 26-10-16-423 §7): the
// bundles the box is pinned to, fetched from assets.discobox.internal into
// agentlayer.StoreDir on its root filesystem. Layers are kept by digest,
// extracted once, and each bundle's tree by manifest digest, its layers side
// by side. Apply fetches only what the store lacks, so an upgrade downloads
// the layers that changed and nothing it already holds.
package bundlestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/sandbox-agent/provision"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

// maxManifestBytes bounds a manifest or an index, which name digests and
// nothing more.
const maxManifestBytes = 4 << 20

// fetchConcurrency is how many layers Apply fetches and extracts at once,
// across all its pins. A bundle is dozens of small layers, one per feature,
// and a pool whose cache is cold answers each from upstream, a round trip
// apiece whatever its size: one at a time, they were most of a cold box's
// wait for its bundles (#1887).
const fetchConcurrency = 8

// stateFile records the trees the store's current and previous pins name,
// which are what it keeps (Store.collect).
const stateFile = agentlayer.StoreDir + "/state.json"

// Fetcher reads a path of the asset host: /<name>/manifests/<digest> or
// /blobs/<digest>. What it returns is checked against its digest by the
// store, never trusted.
type Fetcher interface {
	Fetch(ctx context.Context, path string) (io.ReadCloser, error)
}

// Store is the content store under Root, the box's own root but in tests.
type Store struct {
	Root     string
	Fetcher  Fetcher
	Platform imagecache.Platform
	Logger   *slog.Logger
}

// state is stateFile: the tree each pin resolved to, now and before, and
// which tree each pin digest it kept resolved to, so a pin whose tree the
// store holds is applied with nothing fetched (ADR 26-10-16-423 §7: a box
// booted with its plan in its store fetches nothing).
type state struct {
	// Bundles is the names of the pins applied last, in their order, each
	// with a link at agentlayer.BundleTree.
	Bundles  []string          `json:"bundles,omitempty"`
	Current  []string          `json:"current"`
	Previous []string          `json:"previous,omitempty"`
	Resolved map[string]string `json:"resolved,omitempty"`
}

// treeMeta sits beside a tree, TreeDir(digest)+".json": the layers it is
// made of, which keep them.
type treeMeta struct {
	Layers []string `json:"layers"`
}

func (s *Store) path(p string) string { return filepath.Join(s.Root, filepath.FromSlash(p)) }

func (s *Store) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// Apply makes pins the box's bundles: each pin's tree in the store, linked
// at agentlayer.BundleTree by its name, and the bundles recorded in the
// pins' order (Trees), which is the order provisioning reads them in. A
// bundle no longer pinned loses its link. The trees the current and previous pins name are kept, for
// rollback, and every other tree and every layer no kept tree uses is
// removed.
func (s *Store) Apply(ctx context.Context, pins agentlayer.Pins) error {
	if err := pins.Validate(); err != nil {
		return err
	}
	for _, dir := range []string{agentlayer.LayersDir, agentlayer.TreesDir, agentlayer.BundlesDir} {
		if err := os.MkdirAll(s.path(dir), 0o755); err != nil {
			return err
		}
	}
	recorded, err := s.readState()
	if err != nil {
		s.logger().Warn("read the content store's state; keeping only the current trees", "error", err)
	}
	// Every pin's tree at once, each layer fetched once however many trees
	// hold it, at most fetchConcurrency at a time.
	fetches := &fetches{slots: make(chan struct{}, fetchConcurrency)}
	current := make([]string, len(pins))
	group, groupCtx := errgroup.WithContext(ctx)
	for i, pin := range pins {
		group.Go(func() error {
			tree, err := s.tree(groupCtx, pin, recorded.Resolved, fetches)
			if err != nil {
				return fmt.Errorf("bundle %s@%s: %w", pin.Name, pin.Digest, err)
			}
			current[i] = tree
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	resolved := map[string]string{}
	names := make([]string, 0, len(pins))
	for i, pin := range pins {
		resolved[pin.Digest] = current[i]
		names = append(names, pin.Name)
	}
	for i, name := range names {
		if err := s.point(name, current[i]); err != nil {
			return err
		}
	}
	if err := sweep(s.path(agentlayer.BundlesDir), keep(names), ""); err != nil {
		return err
	}
	// The links are durable before the state that names them is, and the
	// sweep's removals with them.
	if err := fsdurable.SyncDir(s.path(agentlayer.BundlesDir)); err != nil {
		return err
	}
	next := state{Bundles: names, Current: current, Previous: recorded.Previous}
	if !slices.Equal(recorded.Current, current) && len(recorded.Current) > 0 {
		next.Previous = recorded.Current
	}
	// What the previous pins resolved to is kept with their trees.
	for pin, tree := range recorded.Resolved {
		if _, ok := resolved[pin]; !ok && slices.Contains(next.Previous, tree) {
			resolved[pin] = tree
		}
	}
	next.Resolved = resolved
	if err := s.writeState(next); err != nil {
		return err
	}
	return s.collect(next)
}

// Current reports whether the installed bundle trees match the requested pins.
func (s *Store) Current(pins agentlayer.Pins) (bool, error) {
	if err := pins.Validate(); err != nil {
		return false, err
	}
	state, err := s.readState()
	if err != nil {
		return false, err
	}
	if len(state.Bundles) != len(pins) || len(state.Current) != len(pins) {
		return false, nil
	}
	for i, pin := range pins {
		if state.Bundles[i] != pin.Name || state.Resolved[pin.Digest] == "" || state.Resolved[pin.Digest] != state.Current[i] {
			return false, nil
		}
	}
	return true, nil
}

// Trees is where the bundles the store last applied are read under root, in
// the pins' order: what provisioning loads. A store that has applied nothing
// has none.
func Trees(root string) ([]string, error) {
	st, err := (&Store{Root: root}).readState()
	if err != nil {
		return nil, err
	}
	trees := make([]string, 0, len(st.Bundles))
	for _, name := range st.Bundles {
		trees = append(trees, filepath.Join(root, filepath.FromSlash(agentlayer.BundleTree(name))))
	}
	return trees, nil
}

// point makes the link of the bundle name a link to the tree of digest,
// replaced whole and durably.
func (s *Store) point(name, digest string) error {
	link := s.path(agentlayer.BundleTree(name))
	target := "../trees/" + agentlayer.Hex(digest)
	if current, err := os.Readlink(link); err == nil && current == target {
		return nil
	}
	return fsdurable.Symlink(target, link)
}

func keep(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}

// fetches is one Apply's: what is being made, by key, so two pins sharing
// a layer or a tree make it once, and the slots that bound how many layers
// are fetched at once.
type fetches struct {
	flight singleflight.Group
	slots  chan struct{}
}

// once runs fn for key unless a call for it is running already, whose
// result it then shares.
func (f *fetches) once(key string, fn func() (string, error)) (string, error) {
	out, err, _ := f.flight.Do(key, func() (any, error) { return fn() })
	result, _ := out.(string)
	return result, err
}

// layer is Store.layer in a slot, once per digest.
func (f *fetches) layer(ctx context.Context, s *Store, digest string) error {
	_, err := f.once("layer "+digest, func() (string, error) {
		select {
		case f.slots <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		defer func() { <-f.slots }()
		return "", s.layer(ctx, digest)
	})
	return err
}

// tree is the tree of pin's image manifest for the store's platform,
// composed of its layers, fetching what the store lacks, its layers at once.
// It returns the image manifest's digest, which names the tree.
func (s *Store) tree(ctx context.Context, pin agentlayer.Pin, known map[string]string, fetches *fetches) (string, error) {
	if digest, ok := known[pin.Digest]; ok && imagecache.IsDigest(digest) {
		if _, err := os.Stat(s.path(agentlayer.TreeDir(digest) + ".json")); err == nil {
			return digest, nil
		}
	}
	manifest, digest, err := imagecache.ImageManifest(pin.Digest, s.Platform, func(digest string) (imagecache.Manifest, error) {
		read, _, err := s.manifest(ctx, pin.Name, digest)
		return read, err
	})
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(s.path(agentlayer.TreeDir(digest) + ".json")); err == nil {
		return digest, nil
	}
	layers := make([]string, 0, len(manifest.Layers))
	for _, layer := range manifest.Layers {
		if !imagecache.IsDigest(layer.Digest) {
			return "", fmt.Errorf("a layer digest %q is not a sha256 digest", layer.Digest)
		}
		layers = append(layers, layer.Digest)
	}
	// Under Apply's ctx, never a narrower one of this tree's: a layer another
	// pin shares is fetched once, for both, and a cancellation of this tree's
	// own would reach the other as context.Canceled, which a box's boot reads
	// as its shutdown rather than the transient failure it is. So this group
	// cancels nothing; Apply's does, once it holds the first real error.
	var group errgroup.Group
	for _, layer := range layers {
		group.Go(func() error {
			if err := fetches.layer(ctx, s, layer); err != nil {
				return fmt.Errorf("layer %s: %w", layer, err)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return "", err
	}
	// Two pins can resolve to one manifest, whose tree is composed once.
	_, err = fetches.once("compose "+digest, func() (string, error) {
		if _, err := os.Stat(s.path(agentlayer.TreeDir(digest) + ".json")); err == nil {
			return "", nil
		}
		return "", s.compose(digest, layers)
	})
	if err != nil {
		return "", fmt.Errorf("compose its tree: %w", err)
	}
	return digest, nil
}

// manifest fetches the manifest or index digest of name, checked against
// the digest.
func (s *Store) manifest(ctx context.Context, name, digest string) (imagecache.Manifest, string, error) {
	body, err := s.Fetcher.Fetch(ctx, "/"+name+"/manifests/"+digest)
	if err != nil {
		return imagecache.Manifest{}, "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxManifestBytes+1))
	if err != nil {
		return imagecache.Manifest{}, "", fmt.Errorf("read manifest %s: %w", digest, err)
	}
	if len(data) > maxManifestBytes {
		return imagecache.Manifest{}, "", fmt.Errorf("manifest %s is larger than %d bytes", digest, maxManifestBytes)
	}
	if got := digestOf(data); got != digest {
		return imagecache.Manifest{}, "", fmt.Errorf("manifest %s arrived as %s", digest, got)
	}
	manifest, err := imagecache.ParseManifest(data)
	if err != nil {
		return imagecache.Manifest{}, "", fmt.Errorf("manifest %s: %w", digest, err)
	}
	return manifest, digest, nil
}

// layer puts the layer digest in the store, unless its marker says it is
// whole there already — extracted by an earlier Apply, or placed with the
// agent by the pool. The blob is checked against its digest before a byte
// of it is extracted.
func (s *Store) layer(ctx context.Context, digest string) error {
	if _, err := os.Stat(s.path(agentlayer.LayerComplete(digest))); err == nil {
		return nil
	}
	layers := s.path(agentlayer.LayersDir)
	blob, err := os.CreateTemp(layers, ".blob-*")
	if err != nil {
		return err
	}
	defer os.Remove(blob.Name())
	defer blob.Close()
	body, err := s.Fetcher.Fetch(ctx, "/blobs/"+digest)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(blob, hash), body)
	body.Close()
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	if got := "sha256:" + hex.EncodeToString(hash.Sum(nil)); got != digest {
		return fmt.Errorf("arrived as %s", got)
	}
	if _, err := blob.Seek(0, io.SeekStart); err != nil {
		return err
	}
	staged, err := os.MkdirTemp(layers, "."+agentlayer.Hex(digest)+".*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	if err := os.Chmod(staged, 0o755); err != nil {
		return err
	}
	if err := provision.UnpackLayer(blob, staged); err != nil {
		return err
	}
	// The layer is on disk, and its rename too, before the marker that says
	// it is whole: the marker is trusted alone, so a durable one over a layer
	// a hard stop lost would never be extracted again.
	if err := fsdurable.SyncTree(staged); err != nil {
		return err
	}
	dir := s.path(agentlayer.LayerDir(digest))
	// A directory with no marker is a placement or an extraction cut short.
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Rename(staged, dir); err != nil {
		return err
	}
	if err := fsdurable.SyncDir(layers); err != nil {
		return err
	}
	return fsdurable.WriteFile(s.path(agentlayer.LayerComplete(digest)), nil, 0o600)
}

// compose builds the tree of the manifest digest from its layers, side by
// side: each layer's files linked into one directory, which is refused when
// two layers both hold a file at one path.
func (s *Store) compose(digest string, layers []string) error {
	trees := s.path(agentlayer.TreesDir)
	staged, err := os.MkdirTemp(trees, "."+agentlayer.Hex(digest)+".*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	if err := os.Chmod(staged, 0o755); err != nil {
		return err
	}
	for _, layer := range layers {
		if err := overlay(s.path(agentlayer.LayerDir(layer)), staged); err != nil {
			return fmt.Errorf("layer %s: %w", layer, err)
		}
	}
	// The tree is on disk before its metadata, which is what says it is
	// whole, as a layer is before its marker. Its files are links of the
	// layers' synced files, or copies synced as they were made (copyFile), so
	// its directories are what is left.
	if err := fsdurable.SyncDirs(staged); err != nil {
		return err
	}
	dir := s.path(agentlayer.TreeDir(digest))
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Rename(staged, dir); err != nil {
		return err
	}
	if err := fsdurable.SyncDir(trees); err != nil {
		return err
	}
	meta, err := json.Marshal(treeMeta{Layers: layers})
	if err != nil {
		return err
	}
	return fsdurable.WriteFile(dir+".json", meta, 0o600)
}

// overlay links every file of the layer at src into dst.
func overlay(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		existing, statErr := os.Lstat(target)
		switch {
		case d.IsDir():
			if statErr == nil {
				if !existing.IsDir() {
					return fmt.Errorf("%s is a directory here and a file in an earlier layer", rel)
				}
				return nil
			}
			return os.Mkdir(target, info.Mode().Perm())
		case statErr == nil:
			return fmt.Errorf("%s is in an earlier layer too", rel)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			//nolint:gosec // G122: both trees are the store's, under a directory only root writes; the only party that could race these paths is the box's root.
			return os.Symlink(link, target)
		default:
			//nolint:gosec // G122: as above.
			if err := os.Link(p, target); err == nil {
				return nil
			}
			return copyFile(p, target, info.Mode().Perm())
		}
	})
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		// New data, unlike a link: synced here, since compose syncs only the
		// tree's directories.
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (s *Store) readState() (state, error) {
	data, err := os.ReadFile(s.path(stateFile))
	if errors.Is(err, fs.ErrNotExist) {
		return state{}, nil
	}
	if err != nil {
		return state{}, err
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		return state{}, fmt.Errorf("decode %s: %w", stateFile, err)
	}
	return st, nil
}

func (s *Store) writeState(st state) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsdurable.WriteFile(s.path(stateFile), data, 0o600)
}

// collect removes every tree st does not keep and every layer no kept tree
// uses, but the agent's, which CurrentLink runs from. Leftovers of an
// interrupted fetch or composition go too.
func (s *Store) collect(st state) error {
	keepTrees := map[string]bool{}
	keepLayers := map[string]bool{}
	for _, digest := range append(append([]string{}, st.Current...), st.Previous...) {
		keepTrees[agentlayer.Hex(digest)] = true
		data, err := os.ReadFile(s.path(agentlayer.TreeDir(digest) + ".json"))
		if err != nil {
			continue
		}
		var meta treeMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			continue
		}
		for _, layer := range meta.Layers {
			keepLayers[agentlayer.Hex(layer)] = true
		}
	}
	if agent, err := os.Readlink(s.path(agentlayer.CurrentLink)); err == nil {
		keepLayers[filepath.Base(agent)] = true
	}
	var errs []error
	errs = append(errs, sweep(s.path(agentlayer.TreesDir), keepTrees, ".json"))
	errs = append(errs, sweep(s.path(agentlayer.LayersDir), keepLayers, ".complete"))
	return errors.Join(errs...)
}

// sweep removes each entry of dir whose name, less suffix, keep does not
// name.
func sweep(dir string, keep map[string]bool, suffix string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), suffix)
		if keep[name] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
