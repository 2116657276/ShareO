package upload

import (
	"container/list"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultVisibilityMaxEntries = 4096
	defaultVisibilityTTL        = 60 * time.Second

	defaultHotImageCacheBytes = 24 * 1024 * 1024 // 24 MiB
	maxSingleHotImageBytes    = 2 * 1024 * 1024  // 2 MiB
)

type visibilityEntry struct {
	key       string
	visible   bool
	expiresAt time.Time
}

type imageVisibilityCache struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	gen        uint64
	entries    map[string]*list.Element
	lru        *list.List
}

func newImageVisibilityCache(maxEntries int, ttl time.Duration) *imageVisibilityCache {
	return &imageVisibilityCache{
		maxEntries: maxEntries,
		ttl:        ttl,
		entries:    make(map[string]*list.Element, min(maxEntries, 256)),
		lru:        list.New(),
	}
}

func (c *imageVisibilityCache) get(key string, now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return false, false
	}
	entry := elem.Value.(*visibilityEntry)
	if !entry.expiresAt.After(now) {
		c.removeLocked(elem)
		return false, false
	}
	c.lru.MoveToFront(elem)
	return entry.visible, true
}

func (c *imageVisibilityCache) generation() uint64 {
	c.mu.Lock()
	g := c.gen
	c.mu.Unlock()
	return g
}

func (c *imageVisibilityCache) set(key string, visible bool, now time.Time, checkGen bool, expectedGen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if checkGen && c.gen != expectedGen {
		return
	}
	if elem, exists := c.entries[key]; exists {
		c.removeLocked(elem)
	}
	entry := &visibilityEntry{
		key:       key,
		visible:   visible,
		expiresAt: now.Add(c.ttl),
	}
	elem := c.lru.PushFront(entry)
	c.entries[key] = elem
	for len(c.entries) > c.maxEntries {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeLocked(back)
	}
}

func (c *imageVisibilityCache) invalidateKeys(keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	for _, key := range keys {
		if elem, ok := c.entries[key]; ok {
			c.removeLocked(elem)
		}
	}
}

func (c *imageVisibilityCache) invalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.entries = make(map[string]*list.Element, 256)
	c.lru.Init()
}

func (c *imageVisibilityCache) removeLocked(elem *list.Element) {
	entry := elem.Value.(*visibilityEntry)
	delete(c.entries, entry.key)
	c.lru.Remove(elem)
}

// CachedImage holds immutable image bytes in memory for hot-path serving and
// zero-R2-read indexing right after upload.
type CachedImage struct {
	Key         string
	Data        []byte
	ContentType string
	ETag        string
	sizeBytes   int
}

type imageHotCache struct {
	mu       sync.Mutex
	maxBytes int
	curBytes int
	entries  map[string]*list.Element
	lru      *list.List
}

func configuredHotImageCacheBytes() int {
	if raw := strings.TrimSpace(os.Getenv("SHAREO_IMAGE_CACHE_MB")); raw != "" {
		if mb, err := strconv.Atoi(raw); err == nil {
			if mb <= 0 {
				return 0
			}
			if mb > 128 {
				mb = 128
			}
			return mb * 1024 * 1024
		}
	}
	return defaultHotImageCacheBytes
}

func newImageHotCache(maxBytes int) *imageHotCache {
	return &imageHotCache{
		maxBytes: maxBytes,
		entries:  make(map[string]*list.Element, 128),
		lru:      list.New(),
	}
}

func (c *imageHotCache) get(key string) (*CachedImage, bool) {
	if c.maxBytes <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(elem)
	return elem.Value.(*CachedImage), true
}

func (c *imageHotCache) set(key string, data []byte, contentType, etag string) {
	if c.maxBytes <= 0 || key == "" || len(data) == 0 || len(data) > maxSingleHotImageBytes {
		return
	}
	size := len(data) + len(key) + len(contentType) + len(etag) + 128
	if size > c.maxBytes {
		return
	}
	copied := make([]byte, len(data))
	copy(copied, data)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, exists := c.entries[key]; exists {
		c.removeLocked(elem)
	}
	item := &CachedImage{
		Key:         key,
		Data:        copied,
		ContentType: contentType,
		ETag:        etag,
		sizeBytes:   size,
	}
	elem := c.lru.PushFront(item)
	c.entries[key] = elem
	c.curBytes += size
	for c.curBytes > c.maxBytes {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeLocked(back)
	}
}

func (c *imageHotCache) invalidateKeys(keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range keys {
		if elem, ok := c.entries[key]; ok {
			c.removeLocked(elem)
		}
	}
}

func (c *imageHotCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*list.Element, 128)
	c.lru.Init()
	c.curBytes = 0
}

func (c *imageHotCache) removeLocked(elem *list.Element) {
	item := elem.Value.(*CachedImage)
	delete(c.entries, item.Key)
	c.lru.Remove(elem)
	c.curBytes -= item.sizeBytes
	if c.curBytes < 0 {
		c.curBytes = 0
	}
}

var (
	defaultVisibilityCache = newImageVisibilityCache(defaultVisibilityMaxEntries, defaultVisibilityTTL)
	defaultHotImageCache   = newImageHotCache(configuredHotImageCacheBytes())
)

// LookupImageVisibility returns a cached visibility decision if present.
func LookupImageVisibility(objectName string) (bool, bool) {
	return defaultVisibilityCache.get(objectName, time.Now())
}

// ImageVisibilityGeneration returns a monotonic invalidation generation counter
// for the visibility LRU so concurrent unapprovals cannot be overwritten.
func ImageVisibilityGeneration() uint64 {
	return defaultVisibilityCache.generation()
}

// SetImageVisibility caches a visibility decision for objectName.
func SetImageVisibility(objectName string, visible bool) {
	defaultVisibilityCache.set(objectName, visible, time.Now(), false, 0)
}

// SetImageVisibilityIfUnchanged caches a visibility decision only if no
// visibility invalidation occurred since expectedGen was snapshotted.
func SetImageVisibilityIfUnchanged(expectedGen uint64, objectName string, visible bool) {
	defaultVisibilityCache.set(objectName, visible, time.Now(), true, expectedGen)
}

// InvalidateImageVisibility evicts specific object keys from the visibility LRU.
func InvalidateImageVisibility(objectKeys ...string) {
	defaultVisibilityCache.invalidateKeys(objectKeys...)
}

// InvalidateAllImageVisibility clears the entire visibility LRU (e.g. on post
// review, edit, or delete) so unapproved images immediately 404 at origin.
func InvalidateAllImageVisibility() {
	defaultVisibilityCache.invalidateAll()
}

// LookupHotImage returns immutable cached image bytes if present.
// Callers MUST still verify visibility before serving.
func LookupHotImage(objectName string) (*CachedImage, bool) {
	return defaultHotImageCache.get(objectName)
}

// PutHotImage caches immutable image bytes (e.g. pre-warmed medium on upload or on read miss).
func PutHotImage(objectName string, data []byte, contentType, etag string) {
	defaultHotImageCache.set(objectName, data, contentType, etag)
}

// ClearImageCaches clears both visibility and hot-image caches (primarily for tests).
func ClearImageCaches() {
	defaultVisibilityCache.invalidateAll()
	defaultHotImageCache.clear()
}

// MaxSingleHotImageBytes returns the maximum object size eligible for the hot memory cache.
func MaxSingleHotImageBytes() int64 {
	return maxSingleHotImageBytes
}
