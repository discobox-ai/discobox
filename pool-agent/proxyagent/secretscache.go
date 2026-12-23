package proxyagent

import (
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sync"
)

// secretsCache holds SecretsFile as last parsed, by path. Parsing it decodes and
// normalizes every route of every sandbox in the pool, while each reader wants
// one sandbox's entry and reads it many times between changes, so a version of
// the file is parsed once in each process that reads it.
var secretsCache struct {
	mu     sync.Mutex
	byPath map[string]*secretsSnapshot
}

// secretsSnapshot is one parsed version of SecretsFile.
type secretsSnapshot struct {
	// info identifies the version parsed (sameVersion), and pin holds it open
	// (pinFile).
	info  fs.FileInfo
	pin   io.Closer
	doc   secretsDoc
	notes []secretsDocNote
}

// sameVersion reports whether info is of the version of the file that was is of.
// SecretsFile is replaced by rename, so a new version is another file; the size
// and modification time catch one written in place.
func sameVersion(was, info fs.FileInfo) bool {
	return os.SameFile(was, info) && was.Size() == info.Size() && was.ModTime().Equal(info.ModTime())
}

// readSecretsDoc is SecretsFile as it is now (readSecretsSnapshot). A missing
// file is an empty document.
//
// The document and its notes are shared with every other reader and must not be
// changed: a writer changes a clone.
func readSecretsDoc(path string) (secretsDoc, []secretsDocNote, error) {
	snapshot, err := readSecretsSnapshot(path)
	if err != nil {
		return secretsDoc{}, nil, err
	}
	if snapshot == nil {
		return secretsDoc{Clients: map[string][]string{}}, nil, nil
	}
	return snapshot.doc, snapshot.notes, nil
}

// readSecretsSnapshot is the version SecretsFile is at, parsed by
// parseSecretsDoc only when it is not the version already held: the same
// snapshot until the file changes, and nil with no error when there is no file.
func readSecretsSnapshot(path string) (*secretsSnapshot, error) {
	secretsCache.mu.Lock()
	defer secretsCache.mu.Unlock()
	held := secretsCache.byPath[path]
	forget := func() {
		if held != nil {
			_ = held.pin.Close()
			delete(secretsCache.byPath, path)
		}
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		forget()
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The identity and the content are read from one descriptor, so they are of
	// one version whatever replaces the path meanwhile.
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if held != nil && sameVersion(held.info, info) {
		_ = f.Close()
		return held, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	pin := pinFile(f)
	doc, notes, err := parseSecretsDoc(path, data)
	if err != nil {
		// Not held: the next read parses it again.
		_ = pin.Close()
		return nil, err
	}
	forget()
	if secretsCache.byPath == nil {
		secretsCache.byPath = map[string]*secretsSnapshot{}
	}
	snapshot := &secretsSnapshot{info: info, pin: pin, doc: doc, notes: slices.Clip(notes)}
	secretsCache.byPath[path] = snapshot
	return snapshot, nil
}

// clone is a copy of d whose per-sandbox maps can be changed. The entries are
// shared with d, so a writer replaces or deletes a sandbox's entry and never
// changes one in place.
func (d secretsDoc) clone() secretsDoc {
	d.Clients = maps.Clone(d.Clients)
	d.Routes = maps.Clone(d.Routes)
	d.Raw = maps.Clone(d.Raw)
	d.SSH = maps.Clone(d.SSH)
	d.Generations = maps.Clone(d.Generations)
	d.Egress = maps.Clone(d.Egress)
	d.Passthrough = maps.Clone(d.Passthrough)
	d.Destinations = maps.Clone(d.Destinations)
	d.Gateways = maps.Clone(d.Gateways)
	d.Usage = maps.Clone(d.Usage)
	d.Environment = maps.Clone(d.Environment)
	return d
}
