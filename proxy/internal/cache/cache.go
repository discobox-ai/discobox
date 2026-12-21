package cache

import (
	"bufio"
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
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
	// tempInfix is in the name of every temporary file this cache creates. It
	// is random, so FinishHandover can tell this cache's stores in progress
	// from the ones another proxy left behind.
	tempInfix string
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

// entryHeader is the first line of an entry file. Entries written before the
// cache stored a fixed shape hold the origin's status and every header it sent;
// readEntry refuses the ones admission would refuse now and keeps only the
// Content-Type of the rest.
type entryHeader struct {
	StatusCode int
	Headers    http.Header
	CachedAt   time.Time
}

// errUnservable is an entry on disk that admission would refuse today, written
// before the cache stored a fixed shape. Get deletes it.
var errUnservable = errors.New("cache entry predates the stored response shape")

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
	c := &Cache{enabled: cfg.Enabled, dir: cfg.Dir, maxSize: cfg.MaxSizeBytes, matcher: matcher, index: newLRUIndex(), tempInfix: tempMarker + rand.Text() + "-"}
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
	if err != nil {
		// The index forgets the entry along with the bytes it was counting for
		// it. An entry whose file is gone takes nothing on disk, and the pool
		// agent empties this directory underneath a running proxy when it
		// clears the pool's caches, so leaving its size behind would have the
		// ceiling evicting live entries to make room for ones already deleted.
		switch {
		case errors.Is(err, ErrMiss):
			c.stats.Misses++
		case errors.Is(err, errUnservable):
			// Not an error: the request goes to the origin, and the entry's
			// files go with its index slot so a fresh store can replace it.
			c.stats.Misses++
			c.removeEntryFiles(cacheKey(key))
			err = ErrMiss
		default:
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
	// Only what a hit replays is written: the origin's other headers, a
	// Set-Cookie among them, are the first requester's and stay off the
	// pool's disk.
	stored := http.Header{}
	if ct := registryContentType(resp.Header.Get("Content-Type")); ct != "" {
		stored.Set("Content-Type", ct)
	}
	headerData, err := json.Marshal(entryHeader{StatusCode: http.StatusOK, Headers: stored, CachedAt: time.Now().UTC()})
	if err != nil {
		return nil, err
	}
	hash := cacheKey(key)
	file, err := os.CreateTemp(c.dir, hash+c.tempInfix+"*")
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
	// A failed rename leaves the sidecar too. Every store of the key shares it,
	// and during a handover the other proxy can publish an entry at any moment.
	// Deleting the sidecar then would make that entry unreachable.
	if err := os.WriteFile(s.metaPath, []byte(s.key), 0o600); err != nil {
		return err
	}
	if err := os.Rename(s.tempPath, s.path); err != nil {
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
	if header.StatusCode != http.StatusOK || header.Headers.Get("Content-Encoding") != "" {
		_ = file.Close()
		return nil, errUnservable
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
// afterwards: a `.tmp-*` entry whose writer is gone, an entry whose sidecar was
// never written, and a sidecar whose entry was never renamed into place. An
// unreachable entry is worse than wasted space: the index is keyed by the
// cache key that only the sidecar holds, so such an entry can never be found,
// counted against the size ceiling, or evicted, and the LRU bound silently
// stops describing the directory.
//
// While another proxy writes the directory, each of those files may be one of
// its stores in progress, so none is deleted until that proxy has exited. This
// cache's own commits hold c.mu, so none is halfway through here.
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
		case strings.Contains(name, tempMarker):
			if !strings.Contains(name, c.tempInfix) {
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
			_ = os.WriteFile(filepath.Join(c.dir, name+metaSuffix), []byte(key), 0o600)
		}
		delete(sizes, name)
		delete(sidecars, name)
	}
	for name, size := range sizes {
		// A sidecar that does not hold the key its name is the hash of is
		// half written, and does not make the entry reachable.
		meta, err := os.ReadFile(filepath.Join(c.dir, name+metaSuffix))
		if err != nil || cacheKey(string(meta)) != name {
			abandoned = append(abandoned, name)
			continue
		}
		c.stats.CurrentSize += size - c.index.add(string(meta), size)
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
