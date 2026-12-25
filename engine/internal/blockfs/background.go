package blockfs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Timings of background work (variables so tests can shorten them).
var (
	gcDelay           = 10 * time.Minute
	cloudSnapInterval = 60 * time.Second
	walCompactSize    = int64(16 << 20)
	orphanAge         = 2 * time.Hour
	housekeepEvery    = 15 * time.Second
)

// ---------------------------------------------------------------------------
// statistics

// Stats are live counters of a drive.
type Stats struct {
	BytesRead, BytesWritten                           atomic.Int64
	BytesDownloaded, BytesUploaded, BytesPrefetched   atomic.Int64
	Requests, Errors, ChecksumErrors, WriteStalls     atomic.Int64
	DedupBlocks, DedupBytes, ZeroBlocks, PackedBlocks atomic.Int64
	PendingUploads                                    atomic.Int64

	lmu sync.Mutex
	lat map[string]time.Duration
}

func (s *Stats) recordLatency(store string, d time.Duration) {
	s.lmu.Lock()
	defer s.lmu.Unlock()
	if s.lat == nil {
		s.lat = map[string]time.Duration{}
	}
	old, ok := s.lat[store]
	if !ok {
		s.lat[store] = d
		return
	}
	s.lat[store] = (old*7 + d) / 8
}

// StatsSnapshot is a JSON friendly copy of Stats.
type StatsSnapshot struct {
	BytesRead       int64              `json:"bytesRead"`
	BytesWritten    int64              `json:"bytesWritten"`
	BytesDownloaded int64              `json:"bytesDownloaded"`
	BytesUploaded   int64              `json:"bytesUploaded"`
	BytesPrefetched int64              `json:"bytesPrefetched"`
	Requests        int64              `json:"requests"`
	Errors          int64              `json:"errors"`
	ChecksumErrors  int64              `json:"checksumErrors"`
	WriteStalls     int64              `json:"writeStalls"`
	DedupBlocks     int64              `json:"dedupBlocks"`
	DedupBytes      int64              `json:"dedupBytes"`
	ZeroBlocks      int64              `json:"zeroBlocks"`
	PackedBlocks    int64              `json:"packedBlocks"`
	PendingUploads  int64              `json:"pendingUploads"`
	CacheBytes      int64              `json:"cacheBytes"`
	CacheHits       int64              `json:"cacheHits"`
	CacheMisses     int64              `json:"cacheMisses"`
	DirtyBytes      int64              `json:"dirtyBytes"`
	Files           int                `json:"files"`
	Objects         int                `json:"objects"`
	StoredBytes     int64              `json:"storedBytes"`  // bytes of AllCloud objects in the accounts
	LogicalBytes    int64              `json:"logicalBytes"` // total size of the files on the drive
	LatencyMs       map[string]float64 `json:"latencyMs"`
	UploadProblem   string             `json:"uploadProblem,omitempty"` // why the account refuses uploads
}

// Stats returns a snapshot of the counters.
func (f *FS) Stats() StatsSnapshot {
	s := &f.stats
	out := StatsSnapshot{
		BytesRead: s.BytesRead.Load(), BytesWritten: s.BytesWritten.Load(),
		BytesDownloaded: s.BytesDownloaded.Load(), BytesUploaded: s.BytesUploaded.Load(),
		BytesPrefetched: s.BytesPrefetched.Load(), Requests: s.Requests.Load(), Errors: s.Errors.Load(),
		ChecksumErrors: s.ChecksumErrors.Load(), WriteStalls: s.WriteStalls.Load(),
		DedupBlocks: s.DedupBlocks.Load(), DedupBytes: s.DedupBytes.Load(), ZeroBlocks: s.ZeroBlocks.Load(),
		PackedBlocks: s.PackedBlocks.Load(), PendingUploads: s.PendingUploads.Load(),
		CacheBytes: f.cache.bytes(), CacheHits: f.cache.hits.Load(), CacheMisses: f.cache.misses.Load(),
		DirtyBytes: f.DirtyBytes(), LatencyMs: map[string]float64{}, UploadProblem: f.UploadProblem(),
	}
	s.lmu.Lock()
	for k, v := range s.lat {
		out.LatencyMs[k] = float64(v.Microseconds()) / 1000
	}
	s.lmu.Unlock()
	f.mu.RLock()
	out.Files = len(f.st.Nodes)
	out.Objects = len(f.st.Objects)
	for _, o := range f.st.Objects {
		out.StoredBytes += o.Size
	}
	for _, n := range f.st.Nodes {
		if !n.IsDir() && !n.IsLink() {
			out.LogicalBytes += n.Size
		}
	}
	f.mu.RUnlock()
	return out
}

// ---------------------------------------------------------------------------
// flusher: write-back of dirty blocks

func (f *FS) flusher() {
	defer f.wg.Done()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	lastSync := time.Now()
	flushSem := newSemaphore(32)
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-tick.C:
		}
		t := f.Tuning()
		f.dmu.Lock()
		nodes := make([]*Node, 0, len(f.dirtyNodes))
		for n := range f.dirtyNodes {
			nodes = append(nodes, n)
		}
		pressure := f.dirtyBytes > t.DirtyBytes/2
		f.dmu.Unlock()
		flushSem.setLimit(t.Uploaders * 4)
		now := time.Now()
		for _, n := range nodes {
			n.mu.Lock()
			var idxs []int64
			for idx, db := range n.dirty {
				if !db.inflight && (pressure || now.Sub(db.since) >= t.WriteBackDelay) {
					idxs = append(idxs, idx)
				}
			}
			n.mu.Unlock()
			for _, idx := range idxs {
				if !flushSem.tryAcquire() {
					break
				}
				f.wg.Add(1)
				go func(n *Node, idx int64) {
					defer f.wg.Done()
					defer flushSem.release()
					if err := f.flushBlock(n, idx); err != nil {
						f.logf("blockfs: write-back failed, will retry: %v", err)
					}
				}(n, idx)
			}
		}
		if time.Since(lastSync) >= time.Second {
			if err := f.j.sync(); err != nil {
				f.logf("blockfs: journal sync failed: %v", err)
			}
			lastSync = time.Now()
		}
	}
}

// flushAll uploads every dirty block. wait=true blocks until done.
func (f *FS) flushAll(ctx context.Context, wait bool) error {
	f.dmu.Lock()
	nodes := make([]*Node, 0, len(f.dirtyNodes))
	for n := range f.dirtyNodes {
		nodes = append(nodes, n)
	}
	f.dmu.Unlock()
	if !wait {
		for _, n := range nodes {
			f.kick(n)
		}
		return nil
	}
	var wg sync.WaitGroup
	errs := make([]error, len(nodes))
	sem := newSemaphore(16)
	for i, n := range nodes {
		if err := sem.acquire(ctx); err != nil {
			return err
		}
		wg.Add(1)
		go func(i int, n *Node) {
			defer wg.Done()
			defer sem.release()
			errs[i] = f.flushNode(ctx, n)
		}(i, n)
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// housekeeping: capacity refresh, journal compaction, cloud snapshot, GC

func (f *FS) housekeeping() {
	defer f.wg.Done()
	tick := time.NewTicker(housekeepEvery)
	defer tick.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-tick.C:
		}
		f.pool.RefreshUsage(f.ctx, false)
		if f.j.walSize() > walCompactSize {
			if err := f.snapshot(f.ctx, false); err != nil {
				f.logf("blockfs: local snapshot failed: %v", err)
			}
		}
		if time.Since(time.Unix(0, f.lastCloudSnap.Load())) >= cloudSnapInterval {
			if err := f.snapshot(f.ctx, true); err != nil {
				f.logf("blockfs: cloud metadata snapshot failed: %v", err)
			}
		}
		f.gc(f.ctx)
	}
}

func (f *FS) metaPrefix() string { return fmt.Sprintf("allcloud/%s/meta/", f.layout.DriveID) }

// snapshot writes a compact metadata snapshot locally and, if cloud is set
// and anything changed, uploads it to up to two accounts.
func (f *FS) snapshot(ctx context.Context, cloud bool) error {
	if !f.snapshotRunning.CompareAndSwap(false, true) {
		return nil
	}
	defer f.snapshotRunning.Store(false)
	f.mu.RLock()
	seq := f.st.Seq
	if cloud && seq == f.lastCloudSeq && f.lastCloudSnap.Load() != 0 {
		f.mu.RUnlock()
		return nil
	}
	data, err := encodeSnapshot(f.st)
	if err != nil {
		f.mu.RUnlock()
		return err
	}
	rerr := f.j.rotate()
	f.mu.RUnlock()
	if rerr != nil {
		return rerr
	}
	if err := f.j.writeSnapshot(data); err != nil {
		return err
	}
	if !cloud {
		return nil
	}
	key := fmt.Sprintf("%ssnap-%020d-%d.json.gz", f.metaPrefix(), seq, time.Now().UnixNano())
	stores := f.pool.Stores()
	sort.Slice(stores, func(i, j int) bool { return stores[i].ID() < stores[j].ID() })
	ok := 0
	for _, s := range stores {
		if ok >= 2 {
			break
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err := s.Put(cctx, key, data)
		cancel()
		if err != nil {
			f.logf("blockfs: metadata upload to %s failed: %v", s.ID(), err)
			continue
		}
		ok++
		f.pruneSnapshots(ctx, s)
	}
	if ok == 0 && len(stores) > 0 {
		return fmt.Errorf("metadata snapshot not uploaded")
	}
	f.mu.Lock()
	f.lastCloudSeq = seq
	f.mu.Unlock()
	f.lastCloudSnap.Store(time.Now().UnixNano())
	return nil
}

func (f *FS) pruneSnapshots(ctx context.Context, s Store) {
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	list, err := s.List(cctx, f.metaPrefix())
	if err != nil {
		return
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Key > list[j].Key })
	for i, o := range list {
		if i >= 3 && strings.Contains(o.Key, "/meta/snap-") {
			_ = s.Delete(cctx, o.Key)
		}
	}
}

// recoverFromCloud loads the newest snapshot stored in any account.
func (f *FS) recoverFromCloud(ctx context.Context) (*state, error) {
	var best ObjectInfo
	var bestStore Store
	for _, s := range f.pool.Stores() {
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		list, err := s.List(cctx, f.metaPrefix())
		cancel()
		if err != nil {
			f.logf("blockfs: listing metadata on %s: %v", s.ID(), err)
			continue
		}
		for _, o := range list {
			if strings.Contains(o.Key, "/meta/snap-") && o.Key > best.Key {
				best, bestStore = o, s
			}
		}
	}
	if bestStore == nil {
		return nil, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	data, err := bestStore.GetRange(cctx, best.Key, 0, best.Size)
	if err != nil {
		return nil, fmt.Errorf("blockfs: downloading metadata snapshot: %w", err)
	}
	return decodeSnapshot(data)
}

// gc deletes objects no block references any more. An object is only
// deleted after it has been unreferenced for gcDelay *and* a newer cloud
// snapshot (which no longer references it) exists, so crash recovery from
// any journal or snapshot never points at a deleted object.
func (f *FS) gc(ctx context.Context) {
	now := time.Now()
	lastSnap := time.Unix(0, f.lastCloudSnap.Load())
	f.mu.Lock()
	var victims []*Object
	for _, o := range f.st.Objects {
		if o.refs == 0 && !o.deleting && !o.zeroSince.IsZero() && now.Sub(o.zeroSince) > gcDelay && lastSnap.After(o.zeroSince) {
			o.deleting = true
			victims = append(victims, o)
		}
	}
	f.mu.Unlock()
	if len(victims) == 0 {
		return
	}
	if err := f.j.sync(); err != nil {
		f.undelete(victims)
		return
	}
	for _, o := range victims {
		s, ok := f.pool.Get(o.Store)
		if !ok {
			f.undelete([]*Object{o})
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		err := s.Delete(cctx, o.Key)
		cancel()
		if err != nil {
			f.logf("blockfs: gc delete %s: %v", o.Key, err)
			f.undelete([]*Object{o})
			continue
		}
		f.mu.Lock()
		_ = f.applyLog(&op{T: "objdel", ID: o.ID})
		f.mu.Unlock()
		f.cache.dropObject(o.ID)
	}
}

func (f *FS) undelete(objs []*Object) {
	f.mu.Lock()
	for _, o := range objs {
		o.deleting = false
	}
	f.mu.Unlock()
}

// cleanOrphans removes objects that were uploaded but never committed
// (e.g. crash between upload and journal write).
func (f *FS) cleanOrphans() {
	select {
	case <-time.After(2 * time.Minute):
	case <-f.ctx.Done():
		return
	}
	prefix := fmt.Sprintf("allcloud/%s/o/", f.layout.DriveID)
	for _, s := range f.pool.Stores() {
		ctx, cancel := context.WithTimeout(f.ctx, 10*time.Minute)
		list, err := s.List(ctx, prefix)
		cancel()
		if err != nil {
			continue
		}
		f.mu.RLock()
		known := make(map[string]bool, len(f.st.Objects))
		for _, o := range f.st.Objects {
			known[o.Key] = true
		}
		f.mu.RUnlock()
		for _, o := range list {
			if !known[o.Key] && !o.ModTime.IsZero() && time.Since(o.ModTime) > orphanAge {
				ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
				if err := s.Delete(ctx, o.Key); err == nil {
					f.logf("blockfs: removed orphan object %s", o.Key)
				}
				cancel()
			}
		}
	}
}

// rotate moves the current WAL aside so a snapshot can replace it without
// losing records appended meanwhile.
func (j *journal) rotate() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f != nil {
		if err := j.w.Flush(); err != nil {
			return err
		}
		if err := j.f.Sync(); err != nil {
			return err
		}
		_ = j.f.Close()
		j.f, j.w = nil, nil
	}
	old := filepath.Join(j.dir, walName+".old")
	cur := filepath.Join(j.dir, walName)
	if _, err := os.Stat(cur); err != nil {
		return nil
	}
	if _, err := os.Stat(old); err == nil {
		// a previous snapshot did not finish: append instead of overwrite
		return appendFile(old, cur)
	}
	j.size = 0
	return os.Rename(cur, old)
}

func appendFile(dst, src string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}

// ---------------------------------------------------------------------------
// predictive prefetch: record the order in which a game folder is first
// read, replay it as background prefetch on the next launch.

const maxTrace = 50000

type recording struct {
	entries []TraceEntry
	seen    map[TraceEntry]bool
	last    time.Time
}

type tracer struct {
	f        *FS
	mu       sync.Mutex
	rec      map[string]*recording
	replayed map[string]time.Time
}

func newTracer(f *FS) *tracer {
	return &tracer{f: f, rec: map[string]*recording{}, replayed: map[string]time.Time{}}
}

// traceKeyFor returns the "application folder" a path belongs to.
func traceKeyFor(p string) string {
	parts := splitPath(p)
	for i := 0; i+2 < len(parts); i++ {
		if strings.EqualFold(parts[i], "steamapps") && strings.EqualFold(parts[i+1], "common") {
			return fold("/" + strings.Join(parts[:i+3], "/"))
		}
	}
	switch {
	case len(parts) >= 3:
		return fold("/" + strings.Join(parts[:2], "/"))
	case len(parts) == 2:
		return fold("/" + parts[0])
	}
	return ""
}

func (t *tracer) record(key string, ino uint64, off int64) {
	if !t.f.Tuning().PredictiveTrace {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.rec[key]
	if r == nil {
		r = &recording{seen: map[TraceEntry]bool{}}
		t.rec[key] = r
	}
	e := TraceEntry{Ino: ino, Off: off}
	if len(r.entries) < maxTrace && !r.seen[e] {
		r.seen[e] = true
		r.entries = append(r.entries, e)
	}
	r.last = time.Now()
}

func (t *tracer) run() {
	defer t.f.wg.Done()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-t.f.ctx.Done():
			t.persist(true)
			return
		case <-tick.C:
			t.persist(false)
		}
	}
}

// persist stores recordings that went idle. New entries are appended to an
// existing trace so the trace learns from every play session.
func (t *tracer) persist(all bool) {
	t.mu.Lock()
	var done []string
	for k, r := range t.rec {
		if all || time.Since(r.last) > 30*time.Second {
			done = append(done, k)
		}
	}
	recs := make(map[string]*recording, len(done))
	for _, k := range done {
		recs[k] = t.rec[k]
		delete(t.rec, k)
	}
	t.mu.Unlock()
	for k, r := range recs {
		if len(r.entries) < 2 {
			continue
		}
		t.f.mu.Lock()
		old := t.f.st.Traces[k]
		merged := append([]TraceEntry(nil), old...)
		have := make(map[TraceEntry]bool, len(old))
		for _, e := range old {
			have[e] = true
		}
		for _, e := range r.entries {
			if len(merged) >= maxTrace {
				break
			}
			if !have[e] {
				merged = append(merged, e)
			}
		}
		_ = t.f.applyLog(&op{T: "trace", Key: k, Trace: merged})
		t.f.mu.Unlock()
	}
}

func (t *tracer) onOpen(key string) {
	if key == "" || !t.f.Tuning().PredictiveTrace {
		return
	}
	t.f.mu.RLock()
	tr := t.f.st.Traces[key]
	t.f.mu.RUnlock()
	if len(tr) == 0 {
		return
	}
	t.mu.Lock()
	if time.Since(t.replayed[key]) < 15*time.Minute {
		t.mu.Unlock()
		return
	}
	t.replayed[key] = time.Now()
	t.mu.Unlock()
	t.f.wg.Add(1)
	go func() {
		defer t.f.wg.Done()
		t.replay(tr)
	}()
}

// replay prefetches a trace in order, bounded by a share of the RAM cache.
func (t *tracer) replay(tr []TraceEntry) int64 {
	f := t.f
	budget := f.Tuning().ReadCacheBytes * 6 / 10
	var done atomic.Int64
	var wg sync.WaitGroup
	sem := newSemaphore(max(2, f.Tuning().Downloaders/2))
	for _, e := range tr {
		if done.Load() >= budget || f.ctx.Err() != nil {
			break
		}
		f.mu.RLock()
		n := f.st.Nodes[e.Ino]
		var size int64
		if n != nil {
			size = n.Size
		}
		f.mu.RUnlock()
		if n == nil || e.Off >= size {
			continue
		}
		if err := sem.acquire(f.ctx); err != nil {
			break
		}
		wg.Add(1)
		go func(n *Node, off int64) {
			defer wg.Done()
			defer sem.release()
			l := min(int64(PieceSize), size-off)
			buf := make([]byte, l)
			if f.readNode(n, buf, off, true, "") == nil {
				done.Add(l)
				f.stats.BytesPrefetched.Add(l)
			}
		}(n, e.Off)
	}
	wg.Wait()
	return done.Load()
}

// Prefetch replays the recorded trace of the application folder containing
// p (used by the "warm up" action of the game library). It returns the number
// of bytes loaded into RAM.
func (f *FS) Prefetch(p string) (int64, error) {
	key := traceKeyFor(strings.TrimSuffix(p, "/") + "/x/y")
	if key == "" {
		return 0, ErrInval
	}
	f.mu.RLock()
	tr := f.st.Traces[key]
	f.mu.RUnlock()
	if len(tr) == 0 {
		return 0, ErrNoEnt
	}
	return f.tr.replay(tr), nil
}

// TraceInfo reports the recorded trace length per application folder.
func (f *FS) TraceInfo() map[string]int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make(map[string]int, len(f.st.Traces))
	for k, v := range f.st.Traces {
		out[k] = len(v)
	}
	return out
}

// ProbeLayout reads the newest metadata snapshot of a drive stored in the
// pool and returns its layout, so an existing drive can be attached again
// (for example after reinstalling Windows or on another PC).
func ProbeLayout(ctx context.Context, pool *Pool, driveID string) (Layout, error) {
	f := &FS{layout: Layout{DriveID: driveID}, pool: pool, logf: func(string, ...any) {}}
	st, err := f.recoverFromCloud(ctx)
	if err != nil {
		return Layout{}, err
	}
	if st == nil {
		return Layout{}, fmt.Errorf("no metadata for drive %s in these accounts", driveID)
	}
	return st.Layout, nil
}
