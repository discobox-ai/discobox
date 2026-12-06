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
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpguts"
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
	// tempMarker appears in the name of every in-progress entry.
	tempMarker = ".tmp-"
)

// Config controls disk response caching.
type Config struct {
	Enabled      bool
	Dir          string
	MaxSizeBytes int64
	Patterns     []string
	ContentAware bool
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

// Entry is a cached response.
type Entry struct {
	StatusCode int
	Headers    http.Header
	Body       io.ReadCloser
	Size       int64
	CachedAt   time.Time
}

type entryHeader struct {
	StatusCode int
	Headers    http.Header
	CachedAt   time.Time
}

// StreamingPut writes a cache entry while the response streams to the client.
type StreamingPut struct {
	cache      *Cache
	key        string
	path       string
	tempPath   string
	metaPath   string
	file       *os.File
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
	c := &Cache{enabled: cfg.Enabled, dir: cfg.Dir, maxSize: cfg.MaxSizeBytes, matcher: matcher, index: newLRUIndex()}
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
	_ = c.loadIndex()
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
	if err != nil {
		// The index forgets the entry along with the bytes it was counting for
		// it. An entry whose file is gone takes nothing on disk, and the pool
		// agent empties this directory underneath a running proxy when it
		// clears the pool's caches, so leaving its size behind would have the
		// ceiling evicting live entries to make room for ones already deleted.
		if errors.Is(err, ErrMiss) {
			c.stats.Misses++
		} else {
			c.stats.Errors++
		}
		c.stats.CurrentSize -= c.index.remove(key)
		return nil, err
	}
	c.index.access(key)
	c.stats.Hits++
	return entry, nil
}

// OpenBody opens the body of the entry stored under key for an audit read
// (ADR 26-10-08-698 §1). Unlike Get it neither moves the entry in the LRU nor
// counts as a hit or a miss: reading what a sandbox was sent says nothing about
// what the cache should keep. An entry that is not there is ErrMiss.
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
	headerData, err := json.Marshal(entryHeader{StatusCode: resp.StatusCode, Headers: resp.Header.Clone(), CachedAt: time.Now().UTC()})
	if err != nil {
		return nil, err
	}
	hash := cacheKey(key)
	file, err := os.CreateTemp(c.dir, hash+tempMarker+"*")
	if err != nil {
		return nil, err
	}
	if _, err := file.Write(append(headerData, '\n')); err != nil {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return nil, err
	}
	return &StreamingPut{
		cache:      c,
		key:        key,
		path:       filepath.Join(c.dir, hash),
		tempPath:   file.Name(),
		metaPath:   filepath.Join(c.dir, hash+metaSuffix),
		file:       file,
		storedSize: int64(len(headerData) + 1),
		digest:     sha256.New(),
	}, nil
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

func (s *StreamingPut) Commit() error {
	if s == nil || s.finalized {
		return nil
	}
	s.finalized = true
	if err := s.file.Close(); err != nil {
		return err
	}
	// The sidecar is written before the entry is published, not after. It holds
	// the only copy of the cache key and the index is rebuilt from it, so an
	// entry renamed into place without one can never be looked up, counted
	// against the size ceiling, or evicted: a crash in that window used to leak
	// the whole body permanently. In this order the same crash leaks a sidecar
	// of a few dozen bytes, which loadIndex reclaims on the next start.
	if err := os.WriteFile(s.metaPath, []byte(s.key), 0o600); err != nil {
		return err
	}
	if err := os.Rename(s.tempPath, s.path); err != nil {
		_ = os.Remove(s.metaPath)
		return err
	}
	s.cache.recordStore(s.key, s.storedSize)
	return nil
}

func (s *StreamingPut) Abort() error {
	if s == nil || s.finalized {
		return nil
	}
	s.finalized = true
	if s.file != nil {
		_ = s.file.Close()
	}
	return os.Remove(s.tempPath)
}

// RestoreResponse builds a response from cache entry.
func RestoreResponse(entry *Entry, req *http.Request) *http.Response {
	return &http.Response{
		StatusCode:    entry.StatusCode,
		Status:        fmt.Sprintf("%d %s", entry.StatusCode, http.StatusText(entry.StatusCode)),
		Header:        entry.Headers.Clone(),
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
		StatusCode: header.StatusCode,
		Headers:    header.Headers,
		Body:       file,
		Size:       size,
		CachedAt:   header.CachedAt,
	}, nil
}

// openEntry opens the file stored under key and reads its header line,
// returning where the body starts and how long it is.
func (c *Cache) openEntry(key string) (*os.File, entryHeader, int64, int64, error) {
	var header entryHeader
	file, err := os.Open(filepath.Join(c.dir, cacheKey(key)))
	if err != nil {
		return nil, header, 0, 0, ErrMiss
	}
	headerLine, err := bufio.NewReader(file).ReadBytes('\n')
	if err != nil {
		_ = file.Close()
		return nil, header, 0, 0, err
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(headerLine))), &header); err != nil {
		_ = file.Close()
		return nil, header, 0, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, header, 0, 0, err
	}
	offset := int64(len(headerLine))
	return file, header, offset, info.Size() - offset, nil
}

func (c *Cache) recordStore(key string, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.index.add(key, size)
	c.stats.Stores++
	c.stats.CurrentSize += size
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

// loadIndex rebuilds the in-memory index from disk and reclaims everything on
// disk the index cannot describe.
//
// Three kinds of file outlive a crash or a kill, and none of them is reachable
// afterwards: a `.tmp-*` entry whose writer is gone, an entry whose sidecar was
// never written, and a sidecar whose entry was never renamed into place. An
// unreachable entry is worse than wasted space — the index is keyed by the
// cache key that only the sidecar holds, so such an entry can never be found,
// counted against the size ceiling, or evicted, and the LRU bound silently
// stops describing the directory.
//
// Startup is where these can be judged safely. This process has nothing in
// flight, so an incomplete entry now is abandoned rather than pending.
func (c *Cache) loadIndex() error {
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
		case strings.Contains(name, tempMarker):
			abandoned = append(abandoned, name)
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
	for name := range sizes {
		if _, ok := sidecars[name]; !ok {
			abandoned = append(abandoned, name)
			delete(sizes, name)
		}
	}
	for name := range sidecars {
		if _, ok := sizes[name]; !ok {
			abandoned = append(abandoned, name+metaSuffix)
		}
	}
	for _, name := range abandoned {
		_ = os.Remove(filepath.Join(c.dir, name))
	}
	for name, size := range sizes {
		meta, err := os.ReadFile(filepath.Join(c.dir, name+metaSuffix))
		if err != nil {
			continue
		}
		c.index.add(string(meta), size)
		c.stats.CurrentSize += size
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

func (i *lruIndex) add(key string, size int64) {
	if item, ok := i.items[key]; ok {
		item.size = size
		i.list.MoveToBack(item.element)
		return
	}
	item := &lruItem{key: key, size: size}
	item.element = i.list.PushBack(item)
	i.items[key] = item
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

func (m *Matcher) ShouldCacheResponse(resp *http.Response) bool {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	// A 206 carries only the requested range, so storing it as a whole entity
	// would serve a truncated body to the next caller who asks for the lot.
	// VerifyDigestHex catches that for a URL naming its own digest, but returns
	// nil when the path carries none — there, a partial body would be cached
	// silently. Registry clients do use ranges to resume large layer pulls.
	if resp.StatusCode == http.StatusPartialContent {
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

func isDockerResponse(resp *http.Response) bool {
	ct := resp.Header.Get("Content-Type")
	return resp.Header.Get("Docker-Content-Digest") != "" ||
		strings.Contains(ct, "application/vnd.docker.") ||
		strings.Contains(ct, "application/vnd.oci.") ||
		strings.HasPrefix(ct, "application/octet-stream")
}
