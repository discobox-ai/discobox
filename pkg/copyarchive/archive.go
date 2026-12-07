// Package copyarchive implements the restricted, rooted files API copy format.
// It is deliberately separate from the durable sandbox restore format.
package copyarchive

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/discobox-ai/discobox/pkg/tarlinks"
	"github.com/discobox-ai/discobox/pkg/tarsums"
)

const maxEntries = 1000000
const maxDepth = 256

// MaxMetadata bounds the total archive metadata, including skipped paths.
const MaxMetadata = 64 << 20

// Metadata contains only ordinary permissions and timestamps, never ownership.
type Metadata struct {
	Mode       fs.FileMode
	AccessedAt time.Time
	ModifiedAt time.Time
}

func Info(info fs.FileInfo) Metadata {
	return Metadata{info.Mode().Perm(), accessTime(info), info.ModTime()}
}

// Name rejects names that are ambiguous on any supported receiving platform.
// Checking decoded tar names also checks GNU long-name and PAX overrides.
func Name(name string) error {
	if name == "" || len(name) > 4096 || !utf8.ValidString(name) || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") {
		return fmt.Errorf("invalid copy name %q", name)
	}
	if len(name) >= 2 && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) && name[1] == ':' {
		return fmt.Errorf("drive copy name %q", name)
	}
	parts := strings.Split(name, "/")
	if len(parts) > maxDepth {
		return fmt.Errorf("copy nesting exceeds %d", maxDepth)
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || (runtime.GOOS == "windows" && (strings.TrimRight(p, ". ") != p || strings.ContainsAny(p, ":<>\"|?*"))) {
			return fmt.Errorf("unrepresentable copy name %q", name)
		}
		base := strings.ToUpper(strings.SplitN(p, ".", 2)[0])
		if runtime.GOOS == "windows" && (base == "CON" || base == "PRN" || base == "AUX" || base == "NUL" || (len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9')) {
			return fmt.Errorf("reserved copy name %q", name)
		}
		for _, c := range p {
			if c < 32 {
				return fmt.Errorf("control character in copy name %q", name)
			}
		}
	}
	return nil
}

// OpenDirectory pins a directory without following descendant symlinks. Only
// the explicitly selected source root may be resolved before calling this.
func OpenDirectory(name string, create bool) (*os.Root, error) {
	absolute, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}

	// Ancestors of the selected root belong to the caller's path choice (for
	// example macOS /tmp -> /private/tmp). Descendant entry operations below
	// the selected root still use openChild and never traverse a symlink.
	parent := filepath.Dir(absolute)
	if parent == absolute {
		return os.OpenRoot(absolute)
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil && create && errors.Is(err, fs.ErrNotExist) {
		ancestor, err := OpenDirectory(parent, true)
		if err != nil {
			return nil, err
		}
		defer ancestor.Close()
		if err := ancestor.Mkdir(filepath.Base(absolute), 0777); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		return openChild(ancestor, filepath.Base(absolute))
	}
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(resolvedParent)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if create {
		if err := r.Mkdir(filepath.Base(absolute), 0777); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return openChild(r, filepath.Base(absolute))
}

func openChild(r *os.Root, name string) (*os.Root, error) {
	before, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("destination %q is not a directory or is a symlink", name)
	}
	child, err := r.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	f, err := child.Open(".")
	if err != nil {
		child.Close()
		return nil, err
	}
	after, err := f.Stat()
	f.Close()
	if err != nil || !os.SameFile(before, after) {
		child.Close()
		return nil, fmt.Errorf("directory %q changed during copy", name)
	}
	return child, nil
}

// LinkProfile precedes any filesystem member in a link-capable archive.
// Legacy importers reject this member before publishing any entries.
const LinkProfile = "DISCOBOX-COPY-LINKS"

// The custom type makes legacy importers report the marker's name in their
// unsupported-member error, before they interpret the filesystem namespace.
const linkProfileType = 'D'
const skippedPrefix = "skipped/"
const exportError = "DISCOBOX-COPY-ERROR"

const legacyReaderError = "upgrade the discobox CLI to copy link "

// RequireLinkProfile checks the leading member without consuming the stream.
// The fixed header fits in bufio.Reader's default buffer.
func RequireLinkProfile(r *bufio.Reader) error {
	block, err := r.Peek(512)
	if err != nil {
		return err
	}
	h, err := tar.NewReader(bytes.NewReader(block)).Next()
	if err != nil || !isLinkProfile(h) {
		return fmt.Errorf("upgrade the source discobox to export a directory with links")
	}
	return nil
}

func isLinkProfile(h *tar.Header) bool {
	return h.Name == LinkProfile && h.Typeflag == linkProfileType && h.Size == 0 && h.Linkname == "" && len(h.PAXRecords) == 0
}

// refuseLegacyLink exposes the refused path in the legacy reader's
// unsupported-member diagnostic.
func refuseLegacyLink(tw *tarsums.Writer, name string) error {
	message := legacyReaderError + name
	_ = tw.WriteHeader(&tar.Header{Name: message, Typeflag: 'D', Format: tar.FormatPAX})
	return fmt.Errorf("%s%q", legacyReaderError, name)
}

const windowsLinkKind = "discobox.windows.link-kind"

// Export streams a directory from its pinned root. Only the explicitly
// selected source is resolved. Descendant links are archived as target text.
func Export(ctx context.Context, w io.Writer, source string, links bool) error {
	tw := tarsums.NewWriter(w)
	if links {
		if err := tw.WriteHeader(&tar.Header{Name: LinkProfile, Typeflag: linkProfileType}); err != nil {
			return err
		}
	}
	err := exportTree(ctx, tw, source, links)
	if err != nil {
		if links && ctx.Err() == nil {
			// HTTP streaming cannot return a source error after the response starts.
			// A reader sees this record only if the previous member completed.
			message := []byte(err.Error())
			if len(message) > 8192 {
				message = message[:8192]
			}
			if tw.WriteHeader(&tar.Header{Name: exportError, Typeflag: tar.TypeReg, Size: int64(len(message))}) == nil {
				_, _ = tw.Write(message)
				_ = tw.Close()
			}
		}
		return err
	}
	return tw.Close()
}

func exportTree(ctx context.Context, tw *tarsums.Writer, source string, links bool) error {
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	root, err := OpenDirectory(resolved, false)
	if err != nil {
		return err
	}
	defer root.Close()

	index := tarlinks.NewIndex()
	count, metadataBytes := 0, 0
	var walk func(*os.Root, string, string) error
	walk = func(parent *os.Root, base, name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		count++
		metadataBytes += len(name) + 256
		if metadataBytes > MaxMetadata || count > maxEntries {
			return fmt.Errorf("copy limits exceeded at %q", name)
		}
		if name != "" {
			if err := Name(name); err != nil {
				return err
			}
		}
		info, err := parent.Lstat(base)
		if err != nil {
			return fmt.Errorf("source %q: %w", name, err)
		}
		meta := Info(info)
		header := &tar.Header{Name: "files/" + name, Mode: int64(meta.Mode), ModTime: meta.ModifiedAt, AccessTime: meta.AccessedAt, Format: tar.FormatPAX}
		if specialSource(info) {
			if !links {
				return fmt.Errorf("source %q is a special file", name)
			}
			return tw.WriteHeader(&tar.Header{Name: skippedPrefix + name, Typeflag: tar.TypeReg})
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if !links {
				return refuseLegacyLink(tw, name)
			}
			target, err := parent.Readlink(base)
			if err != nil {
				return fmt.Errorf("source link %q: %w", name, err)
			}
			target = filepath.ToSlash(target)
			if err := linkTarget(target); err != nil {
				return fmt.Errorf("source link %q: %w", name, err)
			}
			metadataBytes += len(target)
			if metadataBytes > MaxMetadata {
				return fmt.Errorf("copy metadata exceeds 64 MiB at %q", name)
			}
			header.Typeflag, header.Linkname = tar.TypeSymlink, target
			if kind := sourceLinkKind(info); kind != "" {
				header.PAXRecords = map[string]string{windowsLinkKind: kind}
			}
			return tw.WriteHeader(header)
		}
		if info.IsDir() {
			child, err := openChild(parent, base)
			if err != nil {
				return fmt.Errorf("source directory %q: %w", name, err)
			}
			defer child.Close()
			dir, err := child.Open(".")
			if err != nil {
				return fmt.Errorf("source directory %q: %w", name, err)
			}
			defer dir.Close()
			pinned, err := dir.Stat()
			if err != nil || !os.SameFile(info, pinned) {
				return fmt.Errorf("source directory %q changed during copy", name)
			}
			header.Typeflag = tar.TypeDir
			if err := tw.WriteHeader(header); err != nil {
				return err
			}
			for {
				entries, err := dir.ReadDir(128)
				for _, entry := range entries {
					if err := walk(child, entry.Name(), path.Join(name, entry.Name())); err != nil {
						return err
					}
				}
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return fmt.Errorf("read source directory %q: %w", name, err)
				}
			}
		}

		f, err := parent.OpenFile(base, metadataFlags(), 0)
		if err != nil {
			return fmt.Errorf("open source %q: %w", name, err)
		}
		defer f.Close()
		pinned, err := f.Stat()
		if err != nil || !os.SameFile(info, pinned) {
			return fmt.Errorf("source %q changed during copy", name)
		}
		if target, ok := index.Seen(f, pinned, name); ok {
			if !links {
				return refuseLegacyLink(tw, name)
			}
			header.Typeflag, header.Linkname = tar.TypeLink, "files/"+target
			metadataBytes += len(header.Linkname)
			if metadataBytes > MaxMetadata {
				return fmt.Errorf("copy metadata exceeds 64 MiB at %q", name)
			}
			return tw.WriteHeader(header)
		}
		header.Typeflag, header.Size = tar.TypeReg, pinned.Size()
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if _, err := io.CopyN(tw, &contextReader{ctx, f}, header.Size); err != nil {
			return fmt.Errorf("read source %q: %w", name, err)
		}
		return nil
	}
	return walk(root, ".", "")
}

func linkTarget(target string) error {
	if target == "" || len(target) > 4096 || !utf8.ValidString(target) || strings.ContainsRune(target, 0) {
		return fmt.Errorf("invalid symbolic link target")
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// Import merges completed entries. A failed batch leaves completed files in
// place and leaves a truncated current file's previous target intact.
func Import(ctx context.Context, body io.Reader, destination string, preserve bool, skipped func(string)) error {
	tr := tarsums.NewReader(&contextReader{ctx, body})
	seen := map[string]byte{}
	regular := map[string]fs.FileInfo{}
	var root *os.Root
	var rootCreated, links bool
	defer func() {
		if root != nil {
			_ = root.Close()
		}
	}()
	type directory struct {
		name  string
		meta  Metadata
		apply bool
	}
	dirs := []directory{}
	rootSeen := false
	metadataBytes, count := 0, 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("partial copy: %w", err)
		}
		if count >= maxEntries {
			return fmt.Errorf("copy has too many entries")
		}
		count++
		metadataBytes += len(h.Name) + len(h.Linkname) + 256
		for key, value := range h.PAXRecords {
			metadataBytes += len(key) + len(value)
		}
		if metadataBytes > MaxMetadata {
			return fmt.Errorf("copy metadata exceeds 64 MiB")
		}
		switch {
		case count == 1 && !links && isLinkProfile(h):
			links = true
			count--
			continue
		case links && h.Name == exportError && h.Typeflag == tar.TypeReg && h.Size > 0 && h.Size <= 8192:
			message, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			return fmt.Errorf("copy source: %q", message)
		}
		if len(h.PAXRecords) > 16 {
			return fmt.Errorf("unsupported copy metadata on %q", h.Name)
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir && (!links || (h.Typeflag != tar.TypeSymlink && h.Typeflag != tar.TypeLink)) {
			return fmt.Errorf("unsupported copy member %q", h.Name)
		}
		if h.Typeflag != tar.TypeSymlink && h.Typeflag != tar.TypeLink && h.Linkname != "" {
			return fmt.Errorf("unexpected link target on %q", h.Name)
		}
		if name, ok := strings.CutPrefix(h.Name, skippedPrefix); ok && links && rootSeen {
			if err := Name(name); err != nil {
				return err
			}
			if h.Typeflag != tar.TypeReg || h.Size != 0 || seen[collisionKey(path.Dir(name))] != tar.TypeDir || seen[collisionKey(name)] != 0 {
				return fmt.Errorf("invalid skipped copy member %q", name)
			}
			seen[collisionKey(name)] = tar.TypeReg
			if skipped != nil {
				skipped(name)
			}
			continue
		}
		var name string
		if h.Name == "files/" && h.Typeflag == tar.TypeDir {
			name = "."
			if rootSeen || h.Size != 0 {
				return fmt.Errorf("invalid copy archive root")
			}
			_, initialErr := os.Lstat(destination)
			rootCreated = errors.Is(initialErr, fs.ErrNotExist)
			root, err = OpenDirectory(destination, true)
			if err != nil {
				return err
			}
			rootSeen = true
		} else {
			if !rootSeen {
				return fmt.Errorf("archive must start with files/ directory")
			}
			var ok bool
			name, ok = strings.CutPrefix(h.Name, "files/")
			if !ok {
				return fmt.Errorf("member outside files namespace: %q", h.Name)
			}
			if err := Name(name); err != nil {
				return err
			}
		}
		key := collisionKey(name)
		if seen[key] != 0 {
			return fmt.Errorf("duplicate or colliding copy entry %q", name)
		}
		seen[key] = h.Typeflag
		if name != "." && seen[collisionKey(path.Dir(name))] != tar.TypeDir {
			return fmt.Errorf("copy entry %q precedes its directory", name)
		}
		meta := Metadata{fs.FileMode(h.Mode) & 0777, h.AccessTime, h.ModTime}
		if h.Typeflag == tar.TypeDir {
			if h.Size != 0 {
				return fmt.Errorf("directory with content")
			}
			parent := root
			var closeParent bool
			if name != "." {
				parent, err = openRelativeDirectory(root, path.Dir(name))
				if err != nil {
					return err
				}
				closeParent = true
			}
			created := name == "." && rootCreated
			if name != "." {
				err = parent.Mkdir(path.Base(name), meta.Mode|0700)
				created = err == nil
				if err != nil && !errors.Is(err, fs.ErrExist) {
					if closeParent {
						parent.Close()
					}
					return err
				}
			}
			if closeParent {
				parent.Close()
			}
			child, err := openRelativeDirectory(root, name)
			if err != nil {
				return err
			}
			if created && !preserve {
				f, e := child.Open(".")
				if e != nil {
					return e
				}
				info, e := f.Stat()
				f.Close()
				if e != nil {
					return e
				}
				meta.Mode &= info.Mode().Perm()
			}
			child.Close()
			dirs = append(dirs, directory{name, meta, preserve || created})
			continue
		}
		parent, err := openRelativeDirectory(root, path.Dir(name))
		if err != nil {
			return err
		}
		base := path.Base(name)
		switch h.Typeflag {
		case tar.TypeSymlink:
			var unsupported bool
			unsupported, err = writeSymlink(ctx, parent, base, h.Linkname, h.PAXRecords[windowsLinkKind])
			if unsupported && skipped != nil {
				skipped(name)
			}
		case tar.TypeLink:
			target, ok := strings.CutPrefix(h.Linkname, "files/")
			if !ok || regular[target] == nil {
				err = fmt.Errorf("hard link target %q is not an earlier regular member", h.Linkname)
			} else {
				err = writeHardlink(ctx, root, parent, base, target, regular[target], preserve)
			}
		default:
			var info fs.FileInfo
			info, err = WriteFile(ctx, parent, base, tr, meta, preserve, links)
			if err == nil && links {
				regular[name] = info
			}
		}
		parent.Close()
		if err != nil {
			return fmt.Errorf("partial copy at %q: %w", name, err)
		}
	}
	if !rootSeen {
		return fmt.Errorf("copy archive has no root")
	}
	// Consume the complete HTTP body, including detecting trailing garbage.
	tail := make([]byte, 32768)
	for {
		n, err := body.Read(tail)
		for _, b := range tail[:n] {
			if b != 0 {
				return fmt.Errorf("data follows copy archive")
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if !d.apply {
			continue
		}
		r, err := openRelativeDirectory(root, d.name)
		if err != nil {
			return err
		}
		f, err := r.Open(".")
		r.Close()
		if err != nil {
			return err
		}
		err = apply(f, d.meta, preserve)
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func openRelativeDirectory(root *os.Root, name string) (*os.Root, error) {
	current, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	if name == "." {
		return current, nil
	}
	for _, p := range strings.Split(name, "/") {
		next, err := openChild(current, p)
		current.Close()
		if err != nil {
			return nil, err
		}
		current = next
	}
	return current, nil
}

// WriteFile publishes through a temporary sibling under an already pinned
// destination directory and returns the published inode identity.
func WriteFile(ctx context.Context, root *os.Root, name string, body io.Reader, meta Metadata, preserve, replaceLink bool) (fs.FileInfo, error) {
	if err := Name(name); err != nil {
		return nil, err
	}
	if strings.Contains(name, "/") {
		return nil, fmt.Errorf("file name must be one component")
	}
	existing, err := root.Lstat(name)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if exists && !replaceable(existing, replaceLink) {
		return nil, fmt.Errorf("destination %q is not a regular file", name)
	}
	temporary := ".discobox-copy-" + rand.Text()
	mode := meta.Mode.Perm()
	if exists && existing.Mode().IsRegular() && !preserve {
		mode = existing.Mode().Perm()
	}
	f, err := root.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close(); _ = root.Remove(temporary) }()
	if _, err := io.Copy(f, &contextReader{ctx, body}); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if preserve || (exists && existing.Mode().IsRegular()) {
		if err := apply(f, Metadata{mode, meta.AccessedAt, meta.ModifiedAt}, preserve); err != nil {
			return nil, err
		}
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return info, publish(ctx, root, temporary, name, replaceLink)
}

func apply(f *os.File, meta Metadata, times bool) error {
	if err := f.Chmod(meta.Mode.Perm()); err != nil {
		return err
	}
	if times {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if info.Mode().Perm() != meta.Mode.Perm() {
			return fmt.Errorf("receiving platform cannot preserve requested permission bits")
		}
	}
	if times {
		return setTimes(f, meta.AccessedAt, meta.ModifiedAt)
	}
	return nil
}

// SetMetadata pins a file or directory and never follows its final symlink.
func SetMetadata(name string, mode *uint32, atime, mtime *time.Time) error {
	parent, err := OpenDirectory(filepath.Dir(name), false)
	if err != nil {
		return err
	}
	defer parent.Close()
	before, err := parent.Lstat(filepath.Base(name))
	if err != nil {
		return err
	}
	if before.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("metadata destination is a symlink")
	}
	f, err := parent.OpenFile(filepath.Base(name), metadataFlags(), 0)
	if err != nil {
		return err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) {
		return fmt.Errorf("metadata destination changed")
	}
	if mode != nil {
		if *mode > 0777 {
			return fmt.Errorf("only ordinary permission bits may be preserved")
		}
		if err := f.Chmod(fs.FileMode(*mode)); err != nil {
			return err
		}
	}
	if atime != nil || mtime != nil {
		meta := Info(after)
		if atime != nil {
			meta.AccessedAt = *atime
		}
		if mtime != nil {
			meta.ModifiedAt = *mtime
		}
		return setTimes(f, meta.AccessedAt, meta.ModifiedAt)
	}
	return nil
}

// OpenSourceFile resolves the explicitly selected source link, pins its parent,
// and refuses special files before a blocking read could begin.
func OpenSourceFile(name string) (*os.File, error) {
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return nil, err
	}
	root, err := OpenDirectory(filepath.Dir(resolved), false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(filepath.Base(resolved), readFlags(), 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("source is not a regular file")
	}
	return f, nil
}

func collisionKey(name string) string {
	switch runtime.GOOS {
	case "darwin":
		return strings.ToUpper(norm.NFD.String(name))
	case "windows":
		return strings.ToUpper(name)
	default:
		return name
	}
}
