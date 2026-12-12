package blockfs

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// ErrNotFound is returned by stores for a missing object.
var ErrNotFound = errors.New("object not found")

// Usage describes the capacity of a store as reported by the provider.
type Usage struct {
	Total int64 // -1 if unknown
	Used  int64 // -1 if unknown
	Free  int64 // -1 if unknown
}

// ObjectInfo is returned when listing a store.
type ObjectInfo struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// Store is one cloud account (or one rclone remote) able to hold objects.
// All methods must be safe for concurrent use. Implementations talk directly
// to the provider; they must not spool data to local disk.
type Store interface {
	// ID is a stable identifier of the account.
	ID() string
	// Put uploads data under key, replacing any previous object.
	Put(ctx context.Context, key string, data []byte) error
	// GetRange downloads length bytes starting at off.
	GetRange(ctx context.Context, key string, off, length int64) ([]byte, error)
	// Delete removes an object. Deleting a missing object is not an error.
	Delete(ctx context.Context, key string) error
	// List lists all objects whose key starts with prefix.
	List(ctx context.Context, prefix string) ([]ObjectInfo, error)
	// Usage reports capacity.
	Usage(ctx context.Context) (Usage, error)
}

// Pool is the set of stores backing one drive. It implements the placement
// policy (most free space first) and caches capacity information.
type Pool struct {
	mu       sync.Mutex
	stores   []Store
	byID     map[string]Store
	usage    map[string]Usage
	pending  map[string]int64 // bytes being uploaded per store, not yet in usage
	fetched  time.Time
	refresh  time.Duration
	disabled map[string]time.Time // stores that failed recently
}

// NewPool creates a pool.
func NewPool(stores ...Store) *Pool {
	p := &Pool{byID: map[string]Store{}, usage: map[string]Usage{}, pending: map[string]int64{},
		refresh: 60 * time.Second, disabled: map[string]time.Time{}}
	for _, s := range stores {
		p.stores = append(p.stores, s)
		p.byID[s.ID()] = s
	}
	return p
}

// Stores returns the stores in the pool.
func (p *Pool) Stores() []Store {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Store(nil), p.stores...)
}

// Get returns a store by id.
func (p *Pool) Get(id string) (Store, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.byID[id]
	return s, ok
}

// RefreshUsage re-reads capacity from every store if the cached value is old.
func (p *Pool) RefreshUsage(ctx context.Context, force bool) {
	p.mu.Lock()
	if !force && time.Since(p.fetched) < p.refresh {
		p.mu.Unlock()
		return
	}
	stores := append([]Store(nil), p.stores...)
	p.mu.Unlock()
	res := make(map[string]Usage, len(stores))
	var wg sync.WaitGroup
	var rmu sync.Mutex
	for _, s := range stores {
		wg.Add(1)
		go func(s Store) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			u, err := s.Usage(cctx)
			if err != nil {
				u = Usage{Total: -1, Used: -1, Free: -1}
			}
			rmu.Lock()
			res[s.ID()] = u
			rmu.Unlock()
		}(s)
	}
	wg.Wait()
	p.mu.Lock()
	for id, u := range res {
		if u.Total < 0 {
			if old, ok := p.usage[id]; ok {
				u = old // keep last known
			}
		}
		p.usage[id] = u
		p.pending[id] = 0
	}
	p.fetched = time.Now()
	p.mu.Unlock()
}

// Total sums capacity over all stores. Unknown values are skipped.
func (p *Pool) Total() Usage {
	p.mu.Lock()
	defer p.mu.Unlock()
	var t Usage
	for _, s := range p.stores {
		u, ok := p.usage[s.ID()]
		if !ok {
			continue
		}
		if u.Total > 0 {
			t.Total += u.Total
		}
		if u.Used > 0 {
			t.Used += u.Used
		}
		if u.Free > 0 {
			t.Free += u.Free
		}
	}
	return t
}

// UsageOf returns the cached usage of a store.
func (p *Pool) UsageOf(id string) (Usage, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	u, ok := p.usage[id]
	return u, ok
}

// Pick chooses the store for a new object of size n: the healthy store with
// the most free space. Stores with unknown capacity are used last.
func (p *Pool) Pick(n int64) (Store, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.stores) == 0 {
		return nil, errors.New("blockfs: no cloud account in this drive")
	}
	type cand struct {
		s    Store
		free int64
	}
	var cands []cand
	now := time.Now()
	for _, s := range p.stores {
		if t, bad := p.disabled[s.ID()]; bad && now.Sub(t) < 30*time.Second {
			continue
		}
		free := int64(-1)
		if u, ok := p.usage[s.ID()]; ok && u.Free >= 0 {
			free = u.Free - p.pending[s.ID()]
		}
		cands = append(cands, cand{s, free})
	}
	if len(cands) == 0 { // everything failed recently: try anyway
		for _, s := range p.stores {
			cands = append(cands, cand{s, -1})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].free > cands[j].free })
	c := cands[0]
	if c.free >= 0 && c.free < n {
		return nil, errors.New("blockfs: all cloud accounts are full")
	}
	p.pending[c.s.ID()] += n
	return c.s, nil
}

// MarkFailed temporarily de-prioritises a store after an upload error.
func (p *Pool) MarkFailed(id string) {
	p.mu.Lock()
	p.disabled[id] = time.Now()
	p.mu.Unlock()
}

// MarkOK clears the failure state of a store.
func (p *Pool) MarkOK(id string) {
	p.mu.Lock()
	delete(p.disabled, id)
	p.mu.Unlock()
}
