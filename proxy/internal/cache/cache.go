package cache

import (
	"bufio"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

var (
	ErrDisabled = errors.New("cache disabled")
	ErrMiss     = errors.New("cache miss")
)

const (
	// metaSuffix names the sidecar holding an entry's cache key. The key cannot
	// be recovered from the entry's filename, which is a hash of it, so the
	// sidecar is the only thing that makes an entry addressable.
	metaSuffix = ".meta"
	// tempMarker appears in the name of an in-progress entry written by a
	// release that did not stage its files through fsdurable.
	tempMarker = ".tmp-"
	// maxHeaderLine bounds an entry's header line. A read looks no further for
	// the end of the line, because a file that lost its data can hold no newline
	// at all. A store whose line would be longer is refused, because the origin
	// picks part of the line and no read could open the entry.
	maxHeaderLine = 64 << 10
)

// Config controls disk response caching.
type Config struct {
	Enabled      bool
	Dir          string
	MaxSizeBytes int64
	Patterns     []string
	ContentAware bool
	// Handover says that another proxy may still store entries in Dir. New
	// then deletes no incomplete entry, because the other proxy may be
	// writing it. The caller calls FinishHandover once that proxy has exited.
	Handover bool
}

// Cache is a filesystem-backed response cache with in-memory LRU metadata.
type Cache struct {
	enabled bool
	dir     string
	maxSize int64
	matcher *Matcher
	mu      sync.Mutex
	index   *lruIndex
	stats   Stats
	// staged holds the name of every file this cache is still writing an entry
	// to, so FinishHandover can tell this cache's stores in progress from the
	// ones another proxy left behind. mu guards it.
	staged map[string]struct{}
}

// Stats contains cache counters.
type Stats struct {
	Hits        int64
	Misses      int64
	Stores      int64
	Evictions   int64
	Errors      int64
	CurrentSize int64
}

// Entry is a cached response body and the one header the cache keeps for it.
//
// The digest a key names covers the body and nothing else, and an entry is
// shared by every sandbox of the pool, so the origin that filled it does not
// get to choose the status or the headers the next reader receives. A hit is
// always a 200 that RestoreResponse builds itself.
type Entry struct {
	// ContentType is the registry media type the origin served the body as,
	// or empty when it named none the cache keeps (registryContentType).
	ContentType string
	Body        io.ReadCloser
	Size        int64
	CachedAt    time.Time
}

// entryHeader is the first line of an entry file.
type entryHeader struct {
	// StatusCode is always 200, and this release does not read it. Releases up
	// to v0.21.0-rc.2 answer a hit with it, and they read these entries after a
	// rollback, or while they drain beside this release during an upgrade.
	// Without it they answer with status 0 and no body.
	StatusCode int
	Headers    http.Header
	CachedAt   time.Time
	// BodySize is the number of body bytes that were stored. It is nil in an
	// entry written by a release that did not record it.
	BodySize *int64
}

// line encodes the header line of an entry whose body is bodySize bytes long.
// The line is written before the body, when the size is not known yet, and
// written again over itself at commit. It is therefore padded to a length that
// does not depend on bodySize.
func (h entryHeader) line(bodySize int64) ([]byte, error) {
	h.BodySize = &bodySize
	data, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	pad := len(strconv.FormatInt(math.MaxInt64, 10)) - len(strconv.FormatInt(bodySize, 10))
	return append(data, strings.Repeat(" ", pad)+"\n"...), nil
}

// errNotWhole is an entry on disk whose body is not the length that was stored,
// or whose header line does not say what that length was. Its digest was checked
// when it was stored, so a hit would present the wrong bytes as verified.
var errNotWhole = errors.New("cache entry is not whole")

// StreamingPut writes a cache entry while the response streams to the client.
type StreamingPut struct {
	cache      *Cache
	key        string
	metaPath   string
	header     entryHeader
	file       *fsdurable.File
	bodySize   int64
	storedSize int64
	digest     hash.Hash
	finalized  bool
}

// New creates a cache.
func New(cfg Config) (*Cache, error) {
	matcher, err := NewMatcher(cfg.Patterns, cfg.ContentAware)
	if err != nil {
		return nil, err
	}
	c := &Cache{enabled: cfg.Enabled, dir: cfg.Dir, maxSize: cfg.MaxSizeBytes, matcher: matcher, index: newLRUIndex(), staged: map[string]struct{}{}}
	if !cfg.Enabled {
		return c, nil
	}
	if cfg.Dir == "" {
		return nil, fmt.Errorf("cache dir is required")
	}
	if cfg.MaxSizeBytes <= 0 {
		return nil, fmt.Errorf("cache max size must be positive")
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, err
	}
	_ = c.loadIndex(!cfg.Handover)
	return c, nil
}

// Matcher returns the cache matcher.
func (c *Cache) Matcher() *Matcher {
	if c == nil {
		return nil
	}
	return c.matcher
}

// Stats returns cache counters.
func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

// Get returns a cached response.
func (c *Cache) Get(key string) (*Entry, error) {
	if c == nil || !c.enabled {
		return nil, ErrDisabled
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.index.exists(key) {
		c.stats.Misses++
		return nil, ErrMiss
	}
	entry, err := c.readEntry(key)
	if err != nil && !errors.Is(err, ErrMiss) && !errors.Is(err, errNotWhole) {
		// The file could not be read, which says nothing about what it holds:
		// the process can be out of file descriptors, for example. The entry
		// stays on disk and in the index, and this request goes to the origin.
		c.stats.Errors++
		return nil, err
	}
	if err != nil {
		// The index forgets the entry along with the bytes it was counting for
		// it. An entry whose file is gone takes nothing on disk, and the pool
		// agent empties this directory underneath a running proxy when it
		// clears the pool's caches, so leaving its size behind would have the
		// ceiling evicting live entries to make room for ones already deleted.
		// An entry that is not whole is deleted, because nothing would count
		// its file once the index has forgotten it.
		if errors.Is(err, errNotWhole) {
			c.removeEntryFiles(cacheKey(key))
		}
		c.stats.Misses++
		c.stats.CurrentSize -= c.index.remove(key)
		return nil, ErrMiss
	}
	c.index.access(key)
	c.stats.Hits++
	return entry, nil
}

// OpenBody opens the body of the entry stored under key for an audit read
// (ADR 26-10-08-698 §1). Unlike Get it neither moves the entry in the LRU nor
// counts as a hit or a miss: reading what a sandbox was sent says nothing about
// what the cache should keep. An entry that is not there, or is not whole, is
// ErrMiss.
func (c *Cache) OpenBody(key string) (io.ReadSeekCloser, error) {
	if c == nil || !c.enabled {
		return nil, ErrDisabled
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.index.exists(key) {
		return nil, ErrMiss
	}
	file, _, offset, size, err := c.openEntry(key)
	if errors.Is(err, errNotWhole) {
		return nil, ErrMiss
	}
	if err != nil {
		return nil, err
	}
	return &sectionFile{SectionReader: io.NewSectionReader(file, offset, size), file: file}, nil
}

// sectionFile is the body section of an entry file: a seek is relative to the
// body, so a reader seeking to the start never reads the header line.
type sectionFile struct {
	*io.SectionReader
	file *os.File
}

func (f *sectionFile) Close() error { return f.file.Close() }

// BeginStreamingPut begins a streaming cache write.
func (c *Cache) BeginStreamingPut(key string, resp *http.Response) (*StreamingPut, error) {
	if c == nil || !c.enabled {
		return nil, ErrDisabled
	}
	// Only what a hit replays is written: the origin's other headers, a
	// Set-Cookie among them, are the first requester's and stay off the
	// pool's disk.
	stored := http.Header{}
	if ct := registryContentType(resp.Header.Get("Content-Type")); ct != "" {
		stored.Set("Content-Type", ct)
	}
	header := entryHeader{StatusCode: http.StatusOK, Headers: stored, CachedAt: time.Now().UTC()}
	line, err := header.line(0)
	if err != nil {
		return nil, err
	}
	if len(line) > maxHeaderLine {
		return nil, fmt.Errorf("cache entry header is %d bytes, over the limit of %d", len(line), maxHeaderLine)
	}
	hash := cacheKey(key)
	// The file is made and listed under one lock, so a FinishHandover never
	// finds it unlisted.
	c.mu.Lock()
	file, err := fsdurable.Create(filepath.Join(c.dir, hash), 0o600)
	if err == nil {
		c.staged[filepath.Base(file.Name())] = struct{}{}
	}
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	put := &StreamingPut{
		cache:      c,
		key:        key,
		metaPath:   filepath.Join(c.dir, hash+metaSuffix),
		header:     header,
		file:       file,
		storedSize: int64(len(line)),
		digest:     sha256.New(),
	}
	if _, err := file.Write(line); err != nil {
		_ = put.release()
		return nil, err
	}
	return put, nil
}

func (s *StreamingPut) Write(p []byte) (int, error) {
	if s == nil || s.finalized || s.file == nil {
		return 0, os.ErrClosed
	}
	n, err := s.file.Write(p)
	if n > 0 {
		_, _ = s.digest.Write(p[:n])
		s.bodySize += int64(n)
		s.storedSize += int64(n)
	}
	return n, err
}

func (s *StreamingPut) DigestHex() string {
	if s == nil {
		return ""
	}
	return hex.EncodeToString(s.digest.Sum(nil))
}

func (s *StreamingPut) Size() int64 {
	if s == nil {
		return 0
	}
	return s.bodySize
}

// Commit publishes the entry. The entry and its sidecar are synced to disk
// before Commit returns, so a hard stop of the pool's host afterwards cannot
// leave the entry's name on a file that lost its data.
func (s *StreamingPut) Commit() error {
	if s == nil || s.finalized {
		return nil
	}
	s.finalized = true
	defer func() { _ = s.release() }()
	line, err := s.header.line(s.bodySize)
	if err != nil {
		return err
	}
	if _, err := s.file.WriteAt(line, 0); err != nil {
		return err
	}
	staged, err := s.file.Stat()
	if err != nil {
		return err
	}
	// The body can be large, so it is synced before the lock is taken: every
	// lookup waits for that lock. The sync that file.Commit makes under the lock
	// then has nothing left to write.
	if err := s.file.Sync(); err != nil {
		return err
	}
	// Two stores of one key can commit at once. Publishing the entry and
	// recording its size under one lock keeps the recorded size that of the
	// file whose rename came last.
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	// The sidecar is written before the entry is published, not after. It holds
	// the only copy of the cache key and the index is rebuilt from it, so an
	// entry renamed into place without one can never be looked up, counted
	// against the size ceiling, or evicted: a crash in that window used to leak
	// the whole body permanently. In this order the same crash leaks a sidecar
	// of a few dozen bytes, which loadIndex reclaims on the next start.
	//
	// A failed store leaves the sidecar too. Every store of the key shares it,
	// and during a handover the other proxy can publish an entry at any moment.
	// Deleting the sidecar then would make that entry unreachable.
	if err := fsdurable.WriteFile(s.metaPath, []byte(s.key), 0o600); err != nil {
		return err
	}
	// Commit can fail after the rename, when the directory cannot be synced. The
	// entry is then in place and whole, so it is counted like any other. A hard
	// stop can still lose its name, which costs only a new fetch.
	if err := s.file.Commit(); err != nil && !s.published(staged) {
		return err
	}
	s.cache.recordStore(s.key, s.storedSize)
	return nil
}

// published reports whether the file at the entry's path is staged, the one this
// store wrote.
func (s *StreamingPut) published(staged os.FileInfo) bool {
	entry, err := os.Lstat(filepath.Join(s.cache.dir, cacheKey(s.key)))
	return err == nil && os.SameFile(entry, staged)
}

// release deletes the staged file unless it was committed, and takes it off the
// cache's list. The caller does not hold cache.mu.
func (s *StreamingPut) release() error {
	err := s.file.Discard()
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	delete(s.cache.staged, filepath.Base(s.file.Name()))
	return err
}

func (s *StreamingPut) Abort() error {
	if s == nil || s.finalized {
		return nil
	}
	s.finalized = true
	return s.release()
}

// RestoreResponse builds the response for a hit. Its shape is fixed: status
// 200, Content-Length from the stored body, Docker-Content-Digest from the
// digest req's path names (the one GenerateKey keyed the entry on, and the one
// its body was verified against), and the entry's registry Content-Type.
// Nothing else the origin sent is replayed.
func RestoreResponse(entry *Entry, req *http.Request) *http.Response {
	header := http.Header{}
	header.Set("Content-Length", strconv.FormatInt(entry.Size, 10))
	if entry.ContentType != "" {
		header.Set("Content-Type", entry.ContentType)
	}
	if digest := digestFromPath(req.URL.Path); digest != "" {
		header.Set("Docker-Content-Digest", "sha256:"+digest)
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          entry.Body,
		ContentLength: entry.Size,
		Request:       req,
	}
}

func (c *Cache) readEntry(key string) (*Entry, error) {
	file, header, offset, size, err := c.openEntry(key)
	if err != nil {
		return nil, err
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &Entry{
		ContentType: registryContentType(header.Headers.Get("Content-Type")),
		Body:        file,
		Size:        size,
		CachedAt:    header.CachedAt,
	}, nil
}

// openEntry opens the file stored under key and reads its header line,
// returning where the body starts and how long it is. An entry whose header line
// cannot be parsed, or whose body is not the length the line records, is
// errNotWhole. An entry with no file is ErrMiss.
func (c *Cache) openEntry(key string) (*os.File, entryHeader, int64, int64, error) {
	var header entryHeader
	file, err := os.Open(filepath.Join(c.dir, cacheKey(key)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, header, 0, 0, ErrMiss
	}
	if err != nil {
		return nil, header, 0, 0, err
	}
	headerLine, err := bufio.NewReader(io.LimitReader(file, maxHeaderLine)).ReadBytes('\n')
	if errors.Is(err, io.EOF) {
		_ = file.Close()
		return nil, header, 0, 0, errNotWhole
	}
	if err != nil {
		_ = file.Close()
		return nil, header, 0, 0, err
	}
	if err := json.Unmarshal(headerLine, &header); err != nil {
		_ = file.Close()
		return nil, header, 0, 0, errNotWhole
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, header, 0, 0, err
	}
	offset := int64(len(headerLine))
	size := info.Size() - offset
	if header.BodySize == nil || *header.BodySize != size {
		_ = file.Close()
		return nil, header, 0, 0, errNotWhole
	}
	return file, header, offset, size, nil
}

// recordStore counts an entry just renamed into place, in place of the one it
// replaced on disk, if any. The caller holds c.mu.
func (c *Cache) recordStore(key string, size int64) {
	c.stats.CurrentSize += size - c.index.add(key, size)
	c.stats.Stores++
	c.evictToLimit()
}

// evictToLimit drops least-recently-used entries until the cache is back under
// its ceiling. The caller holds c.mu.
func (c *Cache) evictToLimit() {
	for c.stats.CurrentSize > c.maxSize {
		evictKey, evictSize := c.index.evict()
		if evictKey == "" {
			return
		}
		c.removeEntryFiles(cacheKey(evictKey))
		c.stats.CurrentSize -= evictSize
		c.stats.Evictions++
	}
}

// removeEntryFiles deletes an entry and its sidecar, named by the hashed key.
func (c *Cache) removeEntryFiles(hash string) {
	_ = os.Remove(filepath.Join(c.dir, hash))
	_ = os.Remove(filepath.Join(c.dir, hash+metaSuffix))
}

// FinishHandover reads the directory again, once the proxy that shared it has
// exited, and makes the index describe what is there. It adds the entries that
// proxy stored, drops the ones it evicted, and deletes the incomplete ones it
// left. This cache's own stores in progress are kept.
func (c *Cache) FinishHandover() error {
	if c == nil || !c.enabled {
		return nil
	}
	return c.loadIndex(true)
}

// loadIndex makes the in-memory index describe the entries on disk. When this
// cache is the directory's only writer (sole), it also reclaims everything on
// disk the index cannot describe.
//
// Three kinds of file outlive a crash or a kill, and none of them is reachable
// afterwards: a staged file whose writer is gone, an entry whose sidecar was
// never written, and a sidecar whose entry was never renamed into place. An
// unreachable entry is worse than wasted space: the index is keyed by the
// cache key that only the sidecar holds, so such an entry can never be found,
// counted against the size ceiling, or evicted, and the LRU bound silently
// stops describing the directory.
//
// While another proxy writes the directory, each of those files may be one of
// its stores in progress, so none is deleted until that proxy has exited. This
// cache's own commits hold c.mu, so none is halfway through here.
//
// An entry that is not whole is deleted at once, even beside another proxy. It
// was published under its final name, so no store is still writing it. Its
// sidecar stays until this cache is the only writer, because a store of the same
// key may have just written it. Entries written before the header recorded a
// length are among those deleted: fetching them again costs less than hashing
// all of them here.
func (c *Cache) loadIndex(sole bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	sizes := map[string]int64{}
	sidecars := map[string]struct{}{}
	var abandoned []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		switch {
		case fsdurable.IsStaged(name), strings.Contains(name, tempMarker):
			if _, own := c.staged[name]; !own {
				abandoned = append(abandoned, name)
			}
		case strings.HasSuffix(name, metaSuffix):
			sidecars[strings.TrimSuffix(name, metaSuffix)] = struct{}{}
		default:
			info, err := entry.Info()
			if err != nil {
				continue
			}
			sizes[name] = info.Size()
		}
	}

	// The entries already indexed come first. The other proxy may have
	// replaced one, evicted it, or deleted the sidecar that a restart needs.
	for _, key := range c.index.keys() {
		name := cacheKey(key)
		size, ok := sizes[name]
		if !ok {
			c.stats.CurrentSize -= c.index.remove(key)
			continue
		}
		c.stats.CurrentSize += size - c.index.resize(key, size)
		if _, ok := sidecars[name]; !ok && sole {
			_ = fsdurable.WriteFile(filepath.Join(c.dir, name+metaSuffix), []byte(key), 0o600)
		}
		delete(sizes, name)
		delete(sidecars, name)
	}
	for name, size := range sizes {
		// A sidecar that does not hold the key its name is the hash of is
		// half written, and does not make the entry reachable.
		meta, err := os.ReadFile(filepath.Join(c.dir, name+metaSuffix))
		key := string(meta)
		if err != nil || cacheKey(key) != name {
			abandoned = append(abandoned, name)
			continue
		}
		file, _, _, _, err := c.openEntry(key)
		if errors.Is(err, errNotWhole) {
			_ = os.Remove(filepath.Join(c.dir, name))
			continue
		}
		if err != nil {
			abandoned = append(abandoned, name)
			continue
		}
		_ = file.Close()
		c.stats.CurrentSize += size - c.index.add(key, size)
		delete(sidecars, name)
	}
	for name := range sidecars {
		abandoned = append(abandoned, name+metaSuffix)
	}
	if sole {
		for _, name := range abandoned {
			_ = os.Remove(filepath.Join(c.dir, name))
		}
	}
	// A ceiling that was lowered, or a directory that grew while nothing was
	// evicting it, is brought back into bounds now rather than at the next
	// store, which may never come.
	c.evictToLimit()
	return nil
}

func cacheKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

type lruIndex struct {
	items map[string]*lruItem
	list  *list.List
}

type lruItem struct {
	key     string
	size    int64
	element *list.Element
}

func newLRUIndex() *lruIndex {
	return &lruIndex{items: map[string]*lruItem{}, list: list.New()}
}

// add records key with size as the most recently used entry. It returns the
// size it replaced, zero when key was not there.
func (i *lruIndex) add(key string, size int64) int64 {
	if item, ok := i.items[key]; ok {
		replaced := item.size
		item.size = size
		i.list.MoveToBack(item.element)
		return replaced
	}
	item := &lruItem{key: key, size: size}
	item.element = i.list.PushBack(item)
	i.items[key] = item
	return 0
}

// resize records a new size for key, which must be indexed, without marking it
// used. It returns the size it replaced.
func (i *lruIndex) resize(key string, size int64) int64 {
	item := i.items[key]
	replaced := item.size
	item.size = size
	return replaced
}

// keys returns every indexed key.
func (i *lruIndex) keys() []string {
	return slices.Collect(maps.Keys(i.items))
}

func (i *lruIndex) access(key string) {
	if item, ok := i.items[key]; ok {
		i.list.MoveToBack(item.element)
	}
}

func (i *lruIndex) exists(key string) bool {
	_, ok := i.items[key]
	return ok
}

// remove drops key and returns the size it was recorded with, zero when it was
// not there.
func (i *lruIndex) remove(key string) int64 {
	item, ok := i.items[key]
	if !ok {
		return 0
	}
	i.list.Remove(item.element)
	delete(i.items, key)
	return item.size
}

func (i *lruIndex) evict() (string, int64) {
	element := i.list.Front()
	if element == nil {
		return "", 0
	}
	item, ok := element.Value.(*lruItem)
	if !ok {
		i.list.Remove(element)
		return "", 0
	}
	i.list.Remove(element)
	delete(i.items, item.key)
	return item.key, item.size
}

// Matcher determines cacheable requests and responses.
type Matcher struct {
	patterns     []*regexp.Regexp
	contentAware bool
}

func NewMatcher(patterns []string, contentAware bool) (*Matcher, error) {
	m := &Matcher{contentAware: contentAware}
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
		m.patterns = append(m.patterns, re)
	}
	return m, nil
}

func (m *Matcher) ShouldCache(req *http.Request) bool {
	if m == nil || req == nil || req.Method != http.MethodGet || httpguts.HeaderValuesContainsToken(req.Header.Values("Connection"), "Upgrade") {
		return false
	}
	path := req.URL.Path
	if m.contentAware && strings.Contains(path, "sha256:") && hasDockerAccept(req) {
		return true
	}
	for _, pattern := range m.patterns {
		if pattern.MatchString(path) {
			return req.URL.RawQuery == "" || sha256DigestRe.FindString(path) != ""
		}
	}
	return false
}

// ShouldCacheResponse reports whether resp may fill an entry. Only a 200 is
// stored, since a hit always replays 200: any other 2xx is not the whole entity
// a hit claims to be (a 206 carries only the requested range, which
// VerifyDigestHex catches only for a URL naming its digest) or says something
// about the body the cache would not repeat. Nor is a response with a
// Content-Encoding: its bytes are encoded for the client that asked, and a hit
// replays them with no encoding.
func (m *Matcher) ShouldCacheResponse(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if resp.Header.Get("Content-Encoding") != "" {
		return false
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Cache-Control")), "no-store") {
		return false
	}
	if m.contentAware {
		return isDockerResponse(resp)
	}
	return true
}

// GenerateKey derives the cache key for a request.
//
// Content-addressed URLs are keyed on the digest alone, so one blob is stored
// once however many repositories, tags or registries reference it — which is
// exactly the shape of a pool's traffic, where many sandboxes build from
// overlapping bases. Keying on the path instead stores a private copy per
// repository. This is safe only because a pool shares one set of pull
// credentials: the digest carries no notion of who was authorized for it.
//
// Everything else falls back to host and path, deliberately *excluding* the
// query string. Registry blob fetches answer 307 to a CDN URL whose signature
// lives in the query and changes on every request; keying on the full URL would
// miss every time, silently.
func (m *Matcher) GenerateKey(req *http.Request) string {
	if digest := digestFromPath(req.URL.Path); digest != "" {
		return "sha256:" + digest
	}
	return req.URL.Host + req.URL.Path
}

// digestFromPath returns the lowercase sha256 hex a path names, if any.
func digestFromPath(path string) string {
	matches := sha256DigestRe.FindStringSubmatch(path)
	if len(matches) == 0 {
		return ""
	}
	digest := matches[1]
	if digest == "" && len(matches) > 2 {
		digest = matches[2]
	}
	return strings.ToLower(digest)
}

func (m *Matcher) VerifyDigestHex(path, actual string) error {
	matches := sha256DigestRe.FindStringSubmatch(path)
	if len(matches) == 0 {
		return nil
	}
	expected := strings.ToLower(matches[1])
	if expected == "" && len(matches) > 2 {
		expected = strings.ToLower(matches[2])
	}
	if expected != "" && expected != actual {
		return fmt.Errorf("sha256 mismatch: URL claims %s, body hashes to %s", expected, actual)
	}
	return nil
}

var sha256DigestRe = regexp.MustCompile(`sha256:([a-fA-F0-9]{64})|/([a-fA-F0-9]{64})/`)

func hasDockerAccept(req *http.Request) bool {
	accept := req.Header.Get("Accept")
	return strings.Contains(accept, "application/vnd.docker.") || strings.Contains(accept, "application/vnd.oci.")
}

// registryContentType returns the media type of a Content-Type value the cache
// replays, without its parameters: a Docker or OCI media type, or
// application/octet-stream, which registries serve blobs as. It returns ""
// for anything else, and a hit then carries no Content-Type. The digest does
// not cover this header, so the origin that filled an entry still picks it,
// but only among the types a registry serves.
func registryContentType(value string) string {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	if mediaType == "application/octet-stream" ||
		strings.HasPrefix(mediaType, "application/vnd.docker.") ||
		strings.HasPrefix(mediaType, "application/vnd.oci.") {
		return mediaType
	}
	return ""
}

// isDockerResponse reports whether resp looks like registry content: it names
// its digest, or its Content-Type is one registryContentType keeps, so the
// media type a hit replays is read by the same rule that admitted the body.
func isDockerResponse(resp *http.Response) bool {
	return resp.Header.Get("Docker-Content-Digest") != "" ||
		registryContentType(resp.Header.Get("Content-Type")) != ""
}
