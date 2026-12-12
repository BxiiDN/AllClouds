package blockfs

import (
	"container/list"
	"sync"
	"sync/atomic"
)

// pieceKey identifies a PieceSize piece of a stored object.
type pieceKey struct {
	obj uint64
	off int64 // offset inside the object
}

type cacheEntry struct {
	key  pieceKey
	data []byte
	elem *list.Element
}

// ramCache is a byte-bounded LRU of downloaded pieces. It lives only in RAM.
type ramCache struct {
	mu    sync.Mutex
	max   int64
	size  int64
	lru   *list.List
	items map[pieceKey]*cacheEntry

	hits, misses atomic.Int64
}

func newRAMCache(max int64) *ramCache {
	return &ramCache{max: max, lru: list.New(), items: map[pieceKey]*cacheEntry{}}
}

func (c *ramCache) get(k pieceKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[k]
	if !ok {
		c.misses.Add(1)
		return nil, false
	}
	c.lru.MoveToFront(e.elem)
	c.hits.Add(1)
	return e.data, true
}

func (c *ramCache) has(k pieceKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.items[k]
	return ok
}

func (c *ramCache) put(k pieceKey, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[k]; ok {
		c.size -= int64(len(e.data))
		e.data = data
		c.size += int64(len(data))
		c.lru.MoveToFront(e.elem)
	} else {
		e := &cacheEntry{key: k, data: data}
		e.elem = c.lru.PushFront(e)
		c.items[k] = e
		c.size += int64(len(data))
	}
	c.evictLocked()
}

func (c *ramCache) evictLocked() {
	for c.size > c.max && c.lru.Len() > 0 {
		back := c.lru.Back()
		e := back.Value.(*cacheEntry)
		c.lru.Remove(back)
		delete(c.items, e.key)
		c.size -= int64(len(e.data))
	}
}

// dropObject removes all pieces of an object (after it was deleted).
func (c *ramCache) dropObject(obj uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.items {
		if k.obj == obj {
			c.lru.Remove(e.elem)
			delete(c.items, k)
			c.size -= int64(len(e.data))
		}
	}
}

func (c *ramCache) setMax(max int64) {
	c.mu.Lock()
	c.max = max
	c.evictLocked()
	c.mu.Unlock()
}

func (c *ramCache) bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.size
}

// flight de-duplicates concurrent downloads of the same piece.
type flight struct {
	mu    sync.Mutex
	calls map[pieceKey]*flightCall
}

type flightCall struct {
	wg   sync.WaitGroup
	data []byte
	err  error
}

func (f *flight) begin(k pieceKey) (*flightCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[pieceKey]*flightCall{}
	}
	if c, ok := f.calls[k]; ok {
		return c, false
	}
	c := &flightCall{}
	c.wg.Add(1)
	f.calls[k] = c
	return c, true
}

func (f *flight) end(k pieceKey, c *flightCall) {
	f.mu.Lock()
	delete(f.calls, k)
	f.mu.Unlock()
	c.wg.Done()
}
