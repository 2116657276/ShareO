package service

import (
	"bytes"
	"container/list"
	"encoding/json"
	"io"
	"sync"

	"github.com/klauspost/compress/gzip"
)

const (
	defaultConvCacheMaxUsers    = 2048
	defaultConvCacheMaxBytes    = 32 * 1024 * 1024 // 32 MiB
	convCacheGzipThreshold      = 1024
	convCacheMaxPooledBufCap    = 256 * 1024
	convCacheMaxUserGenMapSize  = 16384
)

var (
	convGzipBufPool = sync.Pool{
		New: func() any { return new(bytes.Buffer) },
	}
	convGzipWriterPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return w
		},
	}
)

type cachedConvPayload struct {
	userID      int64
	onlineEpoch uint64
	jsonBytes   []byte
	gzipBytes   []byte // nil if len(jsonBytes) < convCacheGzipThreshold
	sizeBytes   int
}

type conversationListCache struct {
	mu       sync.Mutex
	maxUsers int
	maxBytes int
	curBytes int
	allGen   uint64
	userGen  map[int64]uint64
	entries  map[int64]*list.Element
	lru      *list.List
}

func newConversationListCache(maxUsers, maxBytes int) *conversationListCache {
	if maxUsers <= 0 {
		maxUsers = defaultConvCacheMaxUsers
	}
	if maxBytes <= 0 {
		maxBytes = defaultConvCacheMaxBytes
	}
	return &conversationListCache{
		maxUsers: maxUsers,
		maxBytes: maxBytes,
		userGen:  make(map[int64]uint64, min(maxUsers, 256)),
		entries:  make(map[int64]*list.Element, min(maxUsers, 256)),
		lru:      list.New(),
	}
}

func (c *conversationListCache) Get(userID int64, onlineEpoch uint64) (jsonBytes, gzipBytes []byte, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, exists := c.entries[userID]
	if !exists {
		return nil, nil, false
	}
	entry := elem.Value.(*cachedConvPayload)
	if entry.onlineEpoch != onlineEpoch {
		c.removeElementLocked(elem)
		return nil, nil, false
	}
	c.lru.MoveToFront(elem)
	return entry.jsonBytes, entry.gzipBytes, true
}

func (c *conversationListCache) GenerationForUser(userID int64) (allGen, userGen uint64) {
	c.mu.Lock()
	allGen = c.allGen
	userGen = c.userGen[userID]
	c.mu.Unlock()
	return allGen, userGen
}

func (c *conversationListCache) Set(userID int64, onlineEpoch uint64, jsonBytes, gzipBytes []byte) {
	c.set(userID, onlineEpoch, jsonBytes, gzipBytes, false, 0, 0)
}

func (c *conversationListCache) SetIfUnchanged(expectedAllGen, expectedUserGen uint64, userID int64, onlineEpoch uint64, jsonBytes, gzipBytes []byte) {
	c.set(userID, onlineEpoch, jsonBytes, gzipBytes, true, expectedAllGen, expectedUserGen)
}

func (c *conversationListCache) set(userID int64, onlineEpoch uint64, jsonBytes, gzipBytes []byte, checkGen bool, expectedAllGen, expectedUserGen uint64) {
	size := len(jsonBytes) + len(gzipBytes) + 128
	if size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if checkGen && (c.allGen != expectedAllGen || c.userGen[userID] != expectedUserGen) {
		return
	}
	if elem, exists := c.entries[userID]; exists {
		c.removeElementLocked(elem)
	}
	entry := &cachedConvPayload{
		userID:      userID,
		onlineEpoch: onlineEpoch,
		jsonBytes:   jsonBytes,
		gzipBytes:   gzipBytes,
		sizeBytes:   size,
	}
	elem := c.lru.PushFront(entry)
	c.entries[userID] = elem
	c.curBytes += size
	for len(c.entries) > c.maxUsers || c.curBytes > c.maxBytes {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeElementLocked(back)
	}
}

func (c *conversationListCache) InvalidateUsers(userIDs ...int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.userGen) > convCacheMaxUserGenMapSize {
		// Prevent unbounded userGen growth over very long uptime by bumping allGen.
		c.allGen++
		c.userGen = make(map[int64]uint64, min(c.maxUsers, 256))
	}
	for _, uid := range userIDs {
		c.userGen[uid]++
		if elem, exists := c.entries[uid]; exists {
			c.removeElementLocked(elem)
		}
	}
}

func (c *conversationListCache) InvalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allGen++
	c.userGen = make(map[int64]uint64, min(c.maxUsers, 256))
	c.entries = make(map[int64]*list.Element, min(c.maxUsers, 256))
	c.lru.Init()
	c.curBytes = 0
}

func (c *conversationListCache) removeElementLocked(elem *list.Element) {
	entry := elem.Value.(*cachedConvPayload)
	delete(c.entries, entry.userID)
	c.lru.Remove(elem)
	c.curBytes -= entry.sizeBytes
	if c.curBytes < 0 {
		c.curBytes = 0
	}
}

func encodeConversationResponse(conversations []ConversationWithMeta) (jsonBytes, gzipBytes []byte, err error) {
	envelope := struct {
		Code    int                   `json:"code"`
		Message string                `json:"message"`
		Data    []*PublicConversation `json:"data"`
	}{
		Code:    0,
		Message: "success",
		Data:    ToPublicConversations(conversations),
	}
	jsonBytes, err = json.Marshal(envelope)
	if err != nil {
		return nil, nil, err
	}
	if len(jsonBytes) >= convCacheGzipThreshold {
		buf := convGzipBufPool.Get().(*bytes.Buffer)
		buf.Reset()
		w := convGzipWriterPool.Get().(*gzip.Writer)
		w.Reset(buf)
		_, werr := w.Write(jsonBytes)
		cerr := w.Close()
		w.Reset(io.Discard)
		convGzipWriterPool.Put(w)
		if werr == nil && cerr == nil {
			gzipBytes = append([]byte(nil), buf.Bytes()...)
		}
		if buf.Cap() <= convCacheMaxPooledBufCap {
			buf.Reset()
			convGzipBufPool.Put(buf)
		}
	}
	return jsonBytes, gzipBytes, nil
}

// Global conversation cache invalidation registry so profile, follow, and post
// moderation services can invalidate active chat caches without circular deps.
var (
	convCacheRegistryMu sync.RWMutex
	convCacheRegistry   = make(map[*conversationListCache]struct{})
)

func registerConversationCache(c *conversationListCache) {
	if c == nil {
		return
	}
	convCacheRegistryMu.Lock()
	convCacheRegistry[c] = struct{}{}
	convCacheRegistryMu.Unlock()
}

func unregisterConversationCache(c *conversationListCache) {
	if c == nil {
		return
	}
	convCacheRegistryMu.Lock()
	delete(convCacheRegistry, c)
	convCacheRegistryMu.Unlock()
}

func registeredConversationCacheCount() int {
	convCacheRegistryMu.RLock()
	n := len(convCacheRegistry)
	convCacheRegistryMu.RUnlock()
	return n
}

// InvalidateConversationCache invalidates cached conversation lists for specific users.
func InvalidateConversationCache(userIDs ...int64) {
	convCacheRegistryMu.RLock()
	defer convCacheRegistryMu.RUnlock()
	for c := range convCacheRegistry {
		c.InvalidateUsers(userIDs...)
	}
}

// InvalidateAllConversationCaches clears all cached conversation lists (e.g. on
// post moderation/deletion or user profile updates).
func InvalidateAllConversationCaches() {
	convCacheRegistryMu.RLock()
	defer convCacheRegistryMu.RUnlock()
	for c := range convCacheRegistry {
		c.InvalidateAll()
	}
}
