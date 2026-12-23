package proxyagent

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"sync"
)

// SecretsFile is one document for the whole pool, and its readers each want
// one sandbox's part of it. They ask far more often than it changes: the pool
// agent on every status poll of every running sandbox, the proxy on every
// poll of a sandbox's raw secrets. Parsing it, and normalizing every route in
// it, is what costs: on a pool with thousands of routes, doing that on each
// read took most of the host's CPU (#2891).
//
// So a process parses it once for each content it has. The file is still read
// on each call and compared byte for byte: another process writes it, and the
// comparison cannot mistake a changed file for the one parsed.
var secretsDocs = struct {
	sync.Mutex
	byPath map[string]parsedSecretsDoc
}{byPath: map[string]parsedSecretsDoc{}}

type parsedSecretsDoc struct {
	data  []byte
	doc   secretsDoc
	notes []secretsDocNote
}

// loadSecretsDoc is the SecretsFile at path as parseSecretsDoc reads it, and an
// empty document where there is none. The document and its notes are shared with every other caller, so nothing may change them, nor a
// map or slice they hold. updateSecretsDoc changes a forUpdate copy.
func loadSecretsDoc(path string) (secretsDoc, []secretsDocNote, error) {
	// Held across the read and the parse: callers that find the file changed
	// parse it once between them, and none puts an older content back.
	secretsDocs.Lock()
	defer secretsDocs.Unlock()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		delete(secretsDocs.byPath, path)
		return secretsDoc{Clients: map[string][]string{}}, nil, nil
	}
	if err != nil {
		return secretsDoc{}, nil, err
	}
	if held, ok := secretsDocs.byPath[path]; ok && bytes.Equal(held.data, data) {
		return held.doc, held.notes, nil
	}
	doc, notes, err := parseSecretsDoc(path, data)
	if err != nil {
		return secretsDoc{}, nil, err
	}
	secretsDocs.byPath[path] = parsedSecretsDoc{data: data, doc: doc, notes: notes}
	return doc, notes, nil
}

// forUpdate is doc with maps of its own, for an update to set and delete
// sandboxes in. What a map holds for a sandbox is still shared, so an update
// replaces a sandbox's entry and never changes it.
func (doc secretsDoc) forUpdate() secretsDoc {
	doc.Clients = maps.Clone(doc.Clients)
	doc.Routes = maps.Clone(doc.Routes)
	doc.Egress = maps.Clone(doc.Egress)
	doc.Passthrough = maps.Clone(doc.Passthrough)
	doc.Gateways = maps.Clone(doc.Gateways)
	doc.Usage = maps.Clone(doc.Usage)
	doc.Destinations = maps.Clone(doc.Destinations)
	doc.Environment = maps.Clone(doc.Environment)
	doc.Raw = maps.Clone(doc.Raw)
	doc.SSH = maps.Clone(doc.SSH)
	doc.Generations = maps.Clone(doc.Generations)
	return doc
}
