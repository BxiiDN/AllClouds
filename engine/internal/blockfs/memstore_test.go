package blockfs

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// memStore is an in-memory cloud account used by the tests. It counts
// requests and can inject failures and corruption.
type memStore struct {
	id      string
	mu      sync.Mutex
	objs    map[string][]byte
	mtimes  map[string]time.Time
	quota   int64
	latency time.Duration

	puts, gets, dels atomic.Int64
	putBytes         atomic.Int64
	failPuts         atomic.Bool
	failGets         atomic.Bool
	rejectPuts       atomic.Bool // answer like a provider that refuses uploads
}

func newMemStore(id string, quota int64) *memStore {
	return &memStore{id: id, objs: map[string][]byte{}, mtimes: map[string]time.Time{}, quota: quota}
}

func (m *memStore) ID() string { return m.id }

func (m *memStore) Put(ctx context.Context, key string, data []byte) error {
	if m.latency > 0 {
		time.Sleep(m.latency)
	}
	if m.failPuts.Load() {
		return errors.New("injected upload failure")
	}
	if m.rejectPuts.Load() {
		return errors.New("terabox c-jp.terabox.com/rest/2.0/pcs/superfile2: HTTP 403")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = append([]byte(nil), data...)
	m.mtimes[key] = time.Now()
	m.puts.Add(1)
	m.putBytes.Add(int64(len(data)))
	return nil
}

func (m *memStore) GetRange(ctx context.Context, key string, off, length int64) ([]byte, error) {
	if m.latency > 0 {
		time.Sleep(m.latency)
	}
	if m.failGets.Load() {
		return nil, errors.New("injected download failure")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gets.Add(1)
	d, ok := m.objs[key]
	if !ok {
		return nil, ErrNotFound
	}
	if off > int64(len(d)) {
		return nil, errors.New("range out of bounds")
	}
	end := min(off+length, int64(len(d)))
	return append([]byte(nil), d[off:end]...), nil
}

func (m *memStore) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	delete(m.mtimes, key)
	m.dels.Add(1)
	return nil
}

func (m *memStore) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ObjectInfo
	for k, v := range m.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, ObjectInfo{Key: k, Size: int64(len(v)), ModTime: m.mtimes[k]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *memStore) Usage(ctx context.Context) (Usage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var used int64
	for _, v := range m.objs {
		used += int64(len(v))
	}
	return Usage{Total: m.quota, Used: used, Free: m.quota - used}, nil
}

func (m *memStore) count(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k := range m.objs {
		if strings.Contains(k, prefix) {
			n++
		}
	}
	return n
}

func (m *memStore) corruptFirstObject(prefix string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.objs {
		if strings.Contains(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return ""
	}
	d := m.objs[keys[0]]
	d[len(d)/2] ^= 0xFF
	return keys[0]
}
