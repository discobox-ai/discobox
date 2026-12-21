package sandboxruntime

import (
	"archive/tar"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxtree"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	"github.com/discobox-ai/discobox/pkg/tarsums"
	"github.com/discobox-ai/discobox/pool-agent/agentcontainers"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/provisioner"
)

// A sandbox's durable tree is the half of it that outlives its container: the
// subtrees a create reuses rather than rebuilds (ADR 0022 §6). Exporting it and
// restoring it elsewhere is what makes a discobox portable (ADR 0123). What it
// holds, and how it is written, is sandboxtree's.
//
// The two halves are not read by the same party. `data` and `sources` are the
// sandbox's, and only the sandbox can say which of its declared paths stay
// behind and where they live, so the sandbox agent's export mode reads them,
// from the sandbox's own image (ADR 0129 §1). `origins` is this pool's, and
// this agent adds it: the bare repository made for the sandbox, or its
// namespace of the pool's cache written out as one (ADR 26-10-10-545 §9).

// ErrTreeExists refuses a restore onto a sandbox this pool already holds.
// Overwriting would merge two sandboxes' data into one tree, and there is no
// reading of "import" that means that.
var ErrTreeExists = errors.New("sandbox data already exists on this pool")

// ErrTreeRefused refuses an import of a tree this pool cannot make a box
// of, before anything of it is kept.
var ErrTreeRefused = errors.New("this pool cannot import the tree")

// ErrSandboxRunning refuses to read a tree out from under a running container.
// A tar of a live tree can catch a git index mid-write or a sqlite file between
// its journal and its pages, and the reader finds out only on the far side of a
// transfer (ADR 0123 §2).
var ErrSandboxRunning = errors.New("sandbox is running; stop it before exporting it")

// ErrExportInProgress refuses a second export of a sandbox while one is
// running: killing the first would cost whoever is reading it.
var ErrExportInProgress = errors.New("this sandbox is already being exported")

// exportAgentPath is where the export container runs the sandbox agent from:
// the agent of the sandbox's platform pin, bound in over the sandbox base
// image, which has none of its own (sandboxAgent).
const exportAgentPath = "/usr/local/bin/discobox-sandbox-agent"

// exportStderrLimit bounds what is kept of the export mode's own account of
// itself: enough for the error that ended it, and not a log.
const exportStderrLimit = 16 * 1024

// ExportTree streams the sandbox's durable tree as a tar archive.
//
// The stream is produced while the caller reads, because the tree is
// gigabytes of workspace and nothing here should hold it. Everything that can
// be refused -- a running sandbox, an image without the export mode, a mode
// that fails before it writes a byte -- is refused before this returns, so it
// is a status. A failure after that reaches the caller as a read error on a
// body that has already begun, which is the same bargain every streaming route
// in this repository makes, and it leaves the archive without its SHA256SUMS,
// so a reader that never saw the error still refuses what it got.
//
// delivered is what the control plane has the sandbox pinned to, which it
// owns: recorded as a create records it, since an archived sandbox, or one
// pinned since its last create, has a record here that does not say so, and
// the agent the tree is read with is the one it names.
func (r *DockerSandboxRuntime) ExportTree(ctx context.Context, sandboxID string, delivered assetcache.Delivery) (io.ReadCloser, error) {
	root := r.sandboxRoot(sandboxID)
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("export sandbox %s: %w", sandboxID, ErrNotFound)
		}
		return nil, fmt.Errorf("export sandbox %s: %w", sandboxID, err)
	}
	// Asked before anything starts, so "it is running" is a status and not a
	// truncated archive. It is not a lock: a start that races this loses the
	// check, which is why stopping first is the caller's job and not a promise
	// made here.
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	// A suspended sandbox's processes hold the tree mid-write as surely as
	// running ones do.
	if err == nil && (sb.Status == StatusRunning || sb.Status == StatusSuspended) {
		return nil, fmt.Errorf("export sandbox %s: %w", sandboxID, ErrSandboxRunning)
	}
	// A cache-delivered source's origin is a namespace of this pool's cache,
	// and travels as the repository it would have been (ADR 26-10-10-545 §9):
	// written under the tree's origins for the length of the export.
	removeOrigins, err := r.exportCachedOrigins(ctx, sandboxID)
	if err != nil {
		return nil, fmt.Errorf("export sandbox %s: %w", sandboxID, err)
	}
	if delivered.Delivered() {
		if err := assetcache.WriteRecord(root, delivered); err != nil {
			removeOrigins()
			return nil, fmt.Errorf("export sandbox %s: record its bundles: %w", sandboxID, err)
		}
	}
	exported, err := r.runExportMode(ctx, sandboxID)
	if err != nil {
		removeOrigins()
		return nil, fmt.Errorf("export sandbox %s: %w", sandboxID, err)
	}
	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer removeOrigins()
		err := composeTree(ctx, writer, exported, filepath.Join(root, sandboxtree.Origins))
		// Closing what the sandbox is still writing ends its container: its next
		// write fails, the copy returns, and the container is removed.
		_ = exported.Close()
		// CloseWithError(nil) is Close, so one call covers both outcomes and the
		// reader sees the failure rather than a clean end of archive.
		_ = writer.CloseWithError(err)
	}()
	return &exportStream{Reader: reader, closer: reader, done: done}, nil
}

// composeTree writes the tree this pool serves: the subtrees the sandbox
// exported, verified and re-emitted, then this pool's own origins, then
// SHA256SUMS.
//
// The sandbox's stream is untrusted input. Its SHA256SUMS is checked as it is
// read, and it may name nothing outside `data` and `sources` -- an `origins`
// entry from the sandbox would stand in for the pool's own. The archive's
// SHA256SUMS is written by the Close at the end and nowhere else, so every early
// return leaves an archive no reader accepts.
func composeTree(ctx context.Context, w io.Writer, exported io.Reader, origins string) error {
	archive := tarsums.NewWriter(w)
	if err := sandboxtree.Copy(archive, tarsums.NewReader(exported), sandboxtree.Data, sandboxtree.Sources); err != nil {
		return fmt.Errorf("read the tree the sandbox exported: %w", err)
	}
	if _, err := os.Lstat(origins); err == nil {
		if err := sandboxtree.NewWriter(archive).AddDir(ctx, origins, sandboxtree.Origins, nil); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		// A sandbox with no client-delivered source has no origins directory.
		// Absent is not empty and not an error: what is there is what travels.
		return err
	}
	return archive.Close()
}

// runExportMode reads the sandbox's `data` and `sources` by running its own
// image in export mode, and returns the archive the mode writes.
//
// The container sees exactly the trees it is to read, read-only, and its
// config for the declarations and user it resolves; nothing else. No network,
// no capability but reading past permissions, a read-only root. It runs as PID
// 1 and starts nothing, so the reads happen in a namespace holding only this
// sandbox's own trees, not on this host as root -- a symlink the sandbox wrote
// resolves inside the sandbox's world, where it always pointed.
func (r *DockerSandboxRuntime) runExportMode(ctx context.Context, sandboxID string) (io.ReadCloser, error) {
	imageID, agent, err := r.exportImage(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	// Read-only, into a container that is not the box and runs only this: the
	// pool's own copy, which nothing in the sandbox reaches.
	mounts := []mount.Mount{{Type: mount.TypeBind, Source: r.daemonPath(agent), Target: exportAgentPath, ReadOnly: true}}
	var subtrees []string
	for _, tree := range []struct {
		subtree, host, target string
	}{
		{sandboxtree.Data, r.sandboxDataRootPath(sandboxID), sandboxDataMount},
		{sandboxtree.Sources, r.sandboxSourcesRoot(sandboxID), sandboxSourcesMount},
		{"", r.sandboxConfigRoot(sandboxID), sandboxConfigMount},
	} {
		if _, err := os.Stat(tree.host); err != nil {
			if os.IsNotExist(err) {
				// A sandbox whose create stopped early may have none of these.
				// What is there is what travels; an absent config means no
				// declarations, so its data travels whole.
				continue
			}
			return nil, err
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: r.daemonPath(tree.host), Target: tree.target, ReadOnly: true})
		if tree.subtree != "" {
			subtrees = append(subtrees, tree.subtree)
		}
	}
	user, err := r.recordedSandboxUser(sandboxID)
	if err != nil {
		return nil, err
	}
	name := sandboxContainerName(r.poolID, sandboxID) + "-export"
	if err := r.removeFinishedExport(ctx, name); err != nil {
		return nil, err
	}
	created, err := r.client.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image:      imageID,
			Entrypoint: []string{exportAgentPath, "export"},
			Cmd:        subtrees,
			// The same user the sandbox boots as, so %HOME% resolves where boot
			// put it (ADR 0129 §1).
			Env:             envList(envWithSandboxUser(nil, user)),
			User:            "0:0",
			Labels:          r.exportLabels(sandboxID),
			AttachStdout:    true,
			AttachStderr:    true,
			NetworkDisabled: true,
		},
		HostConfig: &container.HostConfig{
			Mounts:         mounts,
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			CapAdd:         []string{"DAC_READ_SEARCH"},
			SecurityOpt:    []string{"no-new-privileges"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create export container: %w", err)
	}
	remove := func() {
		// Not the request's context: the container has to go whether or not
		// whoever asked for the export is still there.
		if _, err := r.client.ContainerRemove(context.WithoutCancel(ctx), created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			slog.WarnContext(ctx, "could not remove an export container", "sandboxId", sandboxID, "container", created.ID, "error", err)
		}
	}
	// Attached before it starts, so not a byte of the archive is written before
	// something is reading it.
	attached, err := r.client.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{Stream: true, Stdout: true, Stderr: true})
	if err != nil {
		remove()
		return nil, fmt.Errorf("attach to export container: %w", err)
	}
	if _, err := r.client.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		attached.Close()
		remove()
		return nil, fmt.Errorf("start export container: %w", err)
	}
	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer remove()
		defer attached.Close()
		stderr := &tailBuffer{limit: exportStderrLimit}
		_, copyErr := stdcopy.StdCopy(writer, stderr, attached.Reader)
		_ = writer.CloseWithError(exportModeResult(ctx, r.client, created.ID, copyErr, stderr))
	}()
	stream := &exportStream{closer: reader, done: done}
	// Wait for the archive's first byte before answering: a mode that fails at
	// once -- a manifest it cannot read, a user it cannot resolve -- exits
	// without writing one, and that is an error the caller can still be given
	// as a status.
	buffered := bufio.NewReader(reader)
	if _, err := buffered.Peek(1); err != nil {
		_ = stream.Close()
		return nil, err
	}
	stream.Reader = buffered
	return stream, nil
}

// exportImage resolves the image a sandbox's tree is read with — the
// provider's sandbox base image — and the agent it is delivered to bind into
// it. A sandbox delivered nothing is from before bundles, and has nothing to
// be read with until it is pinned to its bundles.
func (r *DockerSandboxRuntime) exportImage(ctx context.Context, sandboxID string) (string, string, error) {
	if _, ok, err := r.deliveredPins(sandboxID); err != nil {
		return "", "", err
	} else if !ok {
		return "", "", fmt.Errorf("the image to export sandbox %s with: %w", sandboxID, ErrUndelivered)
	}
	agent, ok, err := r.sandboxAgent(ctx, sandboxID)
	if err != nil {
		return "", "", fmt.Errorf("the agent to export sandbox %s with: %w", sandboxID, err)
	}
	if !ok {
		return "", "", fmt.Errorf("the agent to export sandbox %s with: this pool reads no agent layer of its agent bundle", sandboxID)
	}
	// The base image its container runs, which is the pool's current one only
	// until that moves; with no container, the pool's.
	base := r.sandboxBaseImage
	if sb, err := r.GetSandbox(ctx, sandboxID); err == nil && sb.Image != "" {
		base = sb.Image
	}
	imageID, err := r.resolveImage(ctx, sandboxID, base)
	if err != nil {
		return "", "", err
	}
	return imageID, filepath.Join(r.agentsDir(), agentlayer.Hex(agent.Digest), agentBinaryName), nil
}

// exportModeResult is how the export mode ended: nil only when its output was
// copied whole and it exited 0. Its stderr is the reason when it did not.
func exportModeResult(ctx context.Context, docker client.APIClient, containerID string, copyErr error, stderr *tailBuffer) error {
	if copyErr != nil {
		return fmt.Errorf("read the export: %w", copyErr)
	}
	waited := docker.ContainerWait(context.WithoutCancel(ctx), containerID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case result := <-waited.Result:
		if result.StatusCode == 0 {
			return nil
		}
		return fmt.Errorf("the sandbox's export exited %d: %s", result.StatusCode, stderr.message())
	case err := <-waited.Error:
		return fmt.Errorf("wait for the export container: %w", err)
	}
}

// removeFinishedExport clears an export container left behind by an agent that
// stopped mid-export, and refuses to disturb one still running: two exports of
// one sandbox are one too many, and killing the first would cost whoever is
// reading it.
func (r *DockerSandboxRuntime) removeFinishedExport(ctx context.Context, name string) error {
	inspected, err := r.client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		return err
	}
	if inspected.Container.State != nil && inspected.Container.State.Running {
		return ErrExportInProgress
	}
	_, err = r.client.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return err
	}
	return nil
}

// exportLabels mark an export container as this pool's, and deliberately not
// as a sandbox: it carries no agentcontainers.LabelManaged, so nothing that lists this
// pool's sandboxes ever mistakes one for the sandbox it is reading.
func (r *DockerSandboxRuntime) exportLabels(sandboxID string) map[string]string {
	return map[string]string{
		agentcontainers.LabelProject: r.projectID,
		agentcontainers.LabelPool:    r.poolID,
		sandboxLabelSandbox:          sandboxID,
		exportLabel:                  "true",
	}
}

// exportLabel marks a container as an export of a sandbox's tree.
const exportLabel = "io.discobox.export"

// recordedSandboxUser is the user this sandbox's sandbox.json names -- the one
// its boot resolved -- or nobody, for a sandbox whose create never wrote one.
func (r *DockerSandboxRuntime) recordedSandboxUser(sandboxID string) (sandboxuser.User, error) {
	data, err := os.ReadFile(filepath.Join(r.sandboxConfigRoot(sandboxID), sandboxDocumentName))
	if err != nil {
		if os.IsNotExist(err) {
			return sandboxuser.User{}, nil
		}
		return sandboxuser.User{}, err
	}
	var config sandboxconfig.Config
	if err := json.Unmarshal(data, &config); err != nil {
		return sandboxuser.User{}, fmt.Errorf("parse %s: %w", sandboxDocumentName, err)
	}
	return config.User, nil
}

// exportStream is a stream an export produces, whose Close also waits for
// what produces it to finish -- so an export, and the container behind it,
// never outlives whoever was reading it.
type exportStream struct {
	io.Reader
	closer io.Closer
	done   <-chan struct{}
}

func (e *exportStream) Close() error {
	err := e.closer.Close()
	<-e.done
	return err
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if over := len(b.data) - b.limit; over > 0 {
		b.data = b.data[over:]
	}
	return len(p), nil
}

// text is what was kept, less the space around it.
func (b *tailBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.data))
}

func (b *tailBuffer) message() string {
	if text := b.text(); text != "" {
		return text
	}
	return "it gave no reason"
}

// ImportTree restores a durable tree for a sandbox this pool does not yet hold.
// It is both runtimes' one restore.
//
// It writes the tree and nothing else: no container or machine, no proxy
// material, no marker. On a container pool what it leaves behind is exactly
// the shape an archived sandbox has, which is what lets the ordinary create
// that follows adopt it (ADR 0123 §3). On a machine pool `origins` is where
// the pool serves a machine's origins from already, and `data` and `sources`
// are staged: they belong inside a machine, which the create makes, and its
// first placement in an instance copies them in (placeImportedTree, ADR
// 26-12-08-382 §2).
//
// A restore that fails part way removes what it wrote. Half a tree is worse
// than none: it would be adopted by a create just as readily as a whole one,
// and the sandbox would come up with a workspace missing files nobody can name.
func (r *sandboxCore) ImportTree(ctx context.Context, sandboxID string, tree io.Reader) (err error) {
	unlock, err := r.lockPower(ctx, sandboxID, "tree import")
	if err != nil {
		return err
	}
	defer unlock()

	root := r.sandboxRoot(sandboxID)
	if _, statErr := os.Stat(root); statErr == nil {
		return fmt.Errorf("import sandbox %s: %w", sandboxID, ErrTreeExists)
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("import sandbox %s: %w", sandboxID, statErr)
	}
	if mkErr := os.MkdirAll(root, 0o755); mkErr != nil {
		return fmt.Errorf("import sandbox %s: %w", sandboxID, mkErr)
	}
	defer func() {
		if err != nil {
			if rmErr := os.RemoveAll(root); rmErr != nil {
				slog.ErrorContext(ctx, "could not remove a partially restored sandbox tree",
					"sandboxId", sandboxID, "path", root, "error", rmErr)
			}
		}
	}()
	if err := readTree(ctx, tree, root, r.placedTreeOwners); err != nil {
		return fmt.Errorf("import sandbox %s: %w", sandboxID, err)
	}
	return nil
}

// readTree restores a tar into the sandbox tree at rootPath.
//
// Every write goes through an *os.Root opened on that directory, which resolves
// each path component beneath it and refuses one that leaves. That is the
// defense, and a lexical check cannot be: an archive is a file that arrived
// from somewhere else, and the entry that escapes is not the one with ".." in
// its name. It is a symlink this restore wrote a moment ago, from an earlier
// entry in the same archive -- `data/x -> /etc`, then `data/x/passwd` -- which
// is a name entirely inside the tree naming a file entirely outside it. The
// pool agent is root on the pool host, so following one writes anywhere.
//
// The lexical check in sandboxtree.EntryName stays, for the different job it does:
// keeping an archive from carrying a `config/` or a `.discobox-archived` over
// what the create is about to write.
//
// The archive's SHA256SUMS is verified at its end, after the files are written,
// because holding a workspace back until it had been checked would mean holding
// it. A tree that fails the check is an error like any other, and ImportTree
// removes it.
//
// A tree whose `data` and `sources` state more than maxOwners owners other
// than root is refused (ErrTreeRefused) as the next is read; 0 is no limit.
func readTree(ctx context.Context, r io.Reader, rootPath string, maxOwners int) error {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()

	reader := tarsums.NewReader(r)
	// Directory metadata is applied last: writing a file into a directory
	// updates that directory's mtime, and restoring a read-only directory
	// before its contents makes the contents unwritable.
	var dirs []*tar.Header
	owners := map[string]struct{}{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name, err := sandboxtree.EntryName(header.Name)
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeDir && openedByPath(name) {
			return fmt.Errorf("archive entry %q must be a directory", header.Name)
		}
		// What a placement copies, counted as it counts owners.
		if top, _, _ := strings.Cut(name, "/"); maxOwners > 0 && (top == sandboxtree.Data || top == sandboxtree.Sources) {
			if owner, ok := provisioner.TreeOwner(header); ok {
				owners[owner] = struct{}{}
				if len(owners) > maxOwners {
					return fmt.Errorf("%w: its files have more than %d owners other than root, the most this pool gives back when it places a tree", ErrTreeRefused, maxOwners)
				}
			}
		}
		if err := readTreeEntry(reader, header, root, name); err != nil {
			return err
		}
		if header.Typeflag == tar.TypeDir {
			dirs = append(dirs, header)
		}
	}
	// Deepest first, so a parent's mtime is not moved by restoring a child's.
	for i := len(dirs) - 1; i >= 0; i-- {
		name, err := sandboxtree.EntryName(dirs[i].Name)
		if err != nil {
			return err
		}
		if err := restoreMetadata(root, name, dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

// openedByPath reports whether name, a tree entry's clean name, is one the
// pool opens by its path on the host, outside the os.Root a restore writes
// through: a subtree itself, a source's checkout a container binds and a
// machine's placement reads (sources/<slug>), and an origin the Git route
// serves (origins/<slug>.git). Each must be a directory, never a link the
// restore wrote: the pool is root on its host, and would follow it out of
// the tree. Anything below them is read through the sandbox, or archived as
// what it is, and may be a link.
func openedByPath(name string) bool {
	top, rest, _ := strings.Cut(name, "/")
	return rest == "" || (top != sandboxtree.Data && !strings.Contains(rest, "/"))
}

func readTreeEntry(reader io.Reader, header *tar.Header, root *os.Root, name string) error {
	switch header.Typeflag {
	case tar.TypeDir:
		if err := root.MkdirAll(name, 0o700); err != nil {
			return err
		}
		// Metadata is applied in the second pass; ownership is not, because a
		// directory written into by a later entry keeps the ownership set here.
		return root.Lchown(name, header.Uid, header.Gid)
	case tar.TypeReg:
		if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		handle, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		// Bounded by the length the header promised. A tar reader stops there
		// anyway; saying so makes the bound this restore's own rather than
		// something inherited from whoever produced the archive.
		if _, err := io.Copy(handle, io.LimitReader(reader, header.Size)); err != nil {
			handle.Close()
			return err
		}
		// Through the open handle rather than by name: nothing can be swapped
		// for a symlink between the write and the chown if the file is never
		// looked up again.
		if err := restoreFileMetadata(handle, header); err != nil {
			handle.Close()
			return err
		}
		if err := handle.Close(); err != nil {
			return err
		}
		if header.ModTime.IsZero() {
			return nil
		}
		return root.Chtimes(name, header.ModTime, header.ModTime)
	case tar.TypeSymlink:
		if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		// The link's target is written verbatim, including one that points
		// outside the tree: it is resolved inside the sandbox, where the tree is
		// mounted somewhere else entirely, so rewriting or refusing it here
		// would break links that work. Writing it is safe because nothing in
		// this restore follows it -- os.Root resolves every later entry's path
		// itself and refuses one that leaves the tree.
		if err := root.Symlink(header.Linkname, name); err != nil {
			return err
		}
		return root.Lchown(name, header.Uid, header.Gid)
	case tar.TypeLink:
		source, err := sandboxtree.EntryName(header.Linkname)
		if err != nil {
			return err
		}
		if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		// Root.Link takes both names relative to the root and links a symlink
		// source as the link itself rather than its target, so a hard link
		// cannot reach a host file either.
		return root.Link(source, name)
	default:
		// Whatever a future exporter adds, and whatever a hand-made archive
		// holds. Skipping keeps a restore from failing on an entry it does not
		// need; the reader has already advanced past the body.
		return nil
	}
}

// restoreFileMetadata applies ownership and mode to a file through its open
// handle.
func restoreFileMetadata(handle *os.File, header *tar.Header) error {
	if err := handle.Chown(header.Uid, header.Gid); err != nil {
		return err
	}
	// After the chown: on Linux, chown clears setuid and setgid.
	return handle.Chmod(header.FileInfo().Mode().Perm())
}

func restoreMetadata(root *os.Root, name string, header *tar.Header) error {
	if err := root.Lchown(name, header.Uid, header.Gid); err != nil {
		return err
	}
	// After the chown: on Linux, chown clears setuid and setgid.
	if err := root.Chmod(name, header.FileInfo().Mode().Perm()); err != nil {
		return err
	}
	if header.ModTime.IsZero() {
		return nil
	}
	return root.Chtimes(name, header.ModTime, header.ModTime)
}
