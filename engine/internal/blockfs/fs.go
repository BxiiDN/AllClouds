package blockfs

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// File system errors. The FUSE adapter maps them to errno values.
var (
	ErrNoEnt    = errors.New("no such file or directory")
	ErrExist    = errors.New("file exists")
	ErrNotDir   = errors.New("not a directory")
	ErrIsDir    = errors.New("is a directory")
	ErrNotEmpty = errors.New("directory not empty")
	ErrInval    = errors.New("invalid argument")
	ErrIO       = errors.New("input/output error")
	ErrNoSpace  = errors.New("no space left on cloud accounts")
	// ErrUploadsRejected: the cloud account keeps refusing uploads (for example
	// HTTP 403 or an expired sign-in). New writes fail instead of waiting
	// forever; data already written stays in RAM and keeps being retried.
	ErrUploadsRejected = errors.New("the cloud account refuses uploads (sign in again or check the account)")
	ErrBadFH           = errors.New("bad file handle")
	ErrClosed          = errors.New("file system is shut down")
)

// Attr is the stat information of a node.
type Attr struct {
	Ino   uint64
	Mode  uint32
	Size  int64
	Atime int64
	Mtime int64
	Ctime int64
	Btime int64
	Flags uint32
	Nlink uint32
}

// DirEntry is returned by ReadDir.
type DirEntry struct {
	Name string
	Attr Attr
}

// Handle is an open file.
type Handle struct {
	node     *Node
	flags    int
	traceKey string

	mu      sync.Mutex
	nextOff int64 // end of the previous read
	window  int64 // current read-ahead window
	prefTo  int64 // read-ahead already issued up to here
}

// Config describes how to open a drive.
type Config struct {
	Layout  Layout
	Tuning  Tuning
	MetaDir string // local directory for the metadata journal (small)
	Pool    *Pool
	Logf    func(format string, args ...any)
}

// FS is a mounted Cloud SSD drive.
type FS struct {
	layout  Layout
	tuning  atomic.Pointer[Tuning]
	pool    *Pool
	j       *journal
	logf    func(string, ...any)
	metaDir string

	mu sync.RWMutex // protects st and all Node fields except mu/dirty
	st *state

	cache   *ramCache
	fl      flight
	dlSem   *semaphore
	pfSem   *semaphore
	pfTasks *semaphore
	upSem   *semaphore
	pk      *packer

	ufMu      sync.Mutex
	uploading map[[32]byte]*uploadCall

	hmu     sync.Mutex
	handles map[uint64]*Handle
	nextFH  uint64

	dmu        sync.Mutex
	dcond      *sync.Cond
	dirtyBytes int64

	rejectSince atomic.Int64 // unix nano of the first upload refusal since the last success (0 = none)
	rejectMsg   atomic.Value // string: last refusal
	dirtyNodes  map[*Node]struct{}

	tr *tracer

	stats Stats

	lastCloudSnap   atomic.Int64 // unix nanos
	lastCloudSeq    uint64
	ctx             context.Context
	cancel          context.CancelFunc
	wg              sync.WaitGroup
	closed          atomic.Bool
	snapshotRunning atomic.Bool
}

// Open loads (or creates) a drive. Metadata is read from MetaDir; when it
// is missing it is recovered from the newest snapshot stored in the cloud.
func Open(cfg Config) (*FS, error) {
	if err := cfg.Layout.Validate(); err != nil {
		return nil, err
	}
	if cfg.Pool == nil {
		return nil, errors.New("blockfs: no store pool")
	}
	cfg.Tuning.Validate()
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	j, err := openJournal(cfg.MetaDir)
	if err != nil {
		return nil, err
	}
	st, err := j.load()
	if err != nil {
		return nil, fmt.Errorf("blockfs: loading metadata: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &FS{layout: cfg.Layout, pool: cfg.Pool, j: j, logf: logf, metaDir: cfg.MetaDir,
		handles: map[uint64]*Handle{}, nextFH: 1, uploading: map[[32]byte]*uploadCall{}, dirtyNodes: map[*Node]struct{}{}, ctx: ctx, cancel: cancel}
	f.dcond = sync.NewCond(&f.dmu)
	t := cfg.Tuning
	f.tuning.Store(&t)
	f.cache = newRAMCache(t.ReadCacheBytes)
	f.dlSem = newSemaphore(t.Downloaders)
	f.pfSem = newSemaphore(max(1, t.Downloaders/2))
	f.upSem = newSemaphore(t.Uploaders)
	f.pfTasks = newSemaphore(8)
	f.pool.RefreshUsage(ctx, true)
	if st == nil {
		st, err = f.recoverFromCloud(ctx)
		if err != nil {
			cancel()
			return nil, err
		}
		if st == nil {
			st = newState(cfg.Layout)
			logf("blockfs: created new drive %s", cfg.Layout.DriveID)
		} else {
			logf("blockfs: recovered drive %s metadata from cloud", cfg.Layout.DriveID)
		}
		data, err := encodeSnapshot(st)
		if err != nil {
			cancel()
			return nil, err
		}
		if err := j.rotate(); err != nil {
			cancel()
			return nil, err
		}
		if err := j.writeSnapshot(data); err != nil {
			cancel()
			return nil, err
		}
	}
	if st.Layout.BlockSize != cfg.Layout.BlockSize || st.Layout.DriveID != cfg.Layout.DriveID {
		cancel()
		return nil, fmt.Errorf("blockfs: stored layout %+v does not match %+v", st.Layout, cfg.Layout)
	}
	f.st = st
	f.lastCloudSeq = st.Seq
	f.pk = newPacker(f)
	f.tr = newTracer(f)
	f.wg.Add(4)
	go f.flusher()
	go f.housekeeping()
	go f.pk.run()
	go f.tr.run()
	go f.cleanOrphans()
	return f, nil
}

// Layout returns the drive layout.
func (f *FS) Layout() Layout { return f.layout }

// Tuning returns the current tuning.
func (f *FS) Tuning() Tuning { return *f.tuning.Load() }

// SetTuning changes performance parameters on the fly.
func (f *FS) SetTuning(t Tuning) {
	t.Validate()
	f.tuning.Store(&t)
	f.cache.setMax(t.ReadCacheBytes)
	f.dlSem.setLimit(t.Downloaders)
	f.pfSem.setLimit(max(1, t.Downloaders/2))
	f.upSem.setLimit(t.Uploaders)
	f.dmu.Lock()
	f.dcond.Broadcast()
	f.dmu.Unlock()
}

// ---------------------------------------------------------------------------
// metadata helpers (callers hold f.mu)

// applyLog applies a record and appends it to the journal. Caller holds f.mu.
func (f *FS) applyLog(o *op) error {
	if err := f.st.apply(o); err != nil {
		return err
	}
	f.st.Seq++
	if err := f.j.append(o); err != nil {
		f.logf("blockfs: journal append failed: %v", err)
		return ErrIO
	}
	return nil
}

func splitPath(p string) []string {
	p = strings.Trim(strings.ReplaceAll(p, "\\", "/"), "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// lookupLocked resolves a path. Caller holds f.mu (read or write).
func (f *FS) lookupLocked(p string) (*Node, error) {
	n := f.st.Nodes[RootIno]
	for _, c := range splitPath(p) {
		if !n.IsDir() {
			return nil, ErrNotDir
		}
		ino, ok := n.children[fold(c)]
		if !ok {
			return nil, ErrNoEnt
		}
		n = f.st.Nodes[ino]
		if n == nil {
			return nil, ErrNoEnt
		}
	}
	return n, nil
}

func (f *FS) parentLocked(p string) (*Node, string, error) {
	parts := splitPath(p)
	if len(parts) == 0 {
		return nil, "", ErrInval
	}
	dir, err := f.lookupLocked(strings.Join(parts[:len(parts)-1], "/"))
	if err != nil {
		return nil, "", err
	}
	if !dir.IsDir() {
		return nil, "", ErrNotDir
	}
	name := parts[len(parts)-1]
	if name == "." || name == ".." || len(name) > 255 {
		return nil, "", ErrInval
	}
	return dir, name, nil
}

// pathOfLocked rebuilds the path of a node.
func (f *FS) pathOfLocked(n *Node) string {
	var parts []string
	for n != nil && n.Ino != RootIno {
		parts = append(parts, n.Name)
		n = f.st.Nodes[n.Parent]
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return "/" + strings.Join(parts, "/")
}

func attrOf(n *Node) Attr {
	a := Attr{Ino: n.Ino, Mode: n.Mode, Size: n.Size, Atime: n.Atime, Mtime: n.Mtime, Ctime: n.Ctime,
		Btime: n.Btime, Flags: n.Flags, Nlink: 1}
	if n.IsLink() {
		a.Size = int64(len(n.Target))
	}
	if n.IsDir() {
		a.Size = 0
		a.Nlink = 2
	}
	return a
}

// ---------------------------------------------------------------------------
// namespace operations

// Getattr returns the attributes of a path.
func (f *FS) Getattr(p string) (Attr, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	n, err := f.lookupLocked(p)
	if err != nil {
		return Attr{}, err
	}
	return attrOf(n), nil
}

// GetattrFH returns the attributes of an open file (also after unlink).
func (f *FS) GetattrFH(fh uint64) (Attr, error) {
	h, err := f.handle(fh)
	if err != nil {
		return Attr{}, err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return attrOf(h.node), nil
}

func (f *FS) mknode(p string, mode uint32, target string) (*Node, error) {
	if f.closed.Load() {
		return nil, ErrClosed
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	dir, name, err := f.parentLocked(p)
	if err != nil {
		return nil, err
	}
	if _, ok := dir.children[fold(name)]; ok {
		return nil, ErrExist
	}
	now := time.Now().UnixNano()
	n := &Node{Ino: f.st.NextIno, Parent: dir.Ino, Name: name, Mode: mode, Atime: now, Mtime: now,
		Ctime: now, Btime: now, Target: target}
	if mode&ModeTypeMask == ModeDir {
		n.Flags = 0x10 // FILE_ATTRIBUTE_DIRECTORY
	} else {
		n.Flags = 0x20 // FILE_ATTRIBUTE_ARCHIVE
	}
	if err := f.applyLog(&op{T: "node", N: n}); err != nil {
		return nil, err
	}
	dir.Mtime, dir.Ctime = now, now
	return f.st.Nodes[n.Ino], nil
}

// Mkdir creates a directory.
func (f *FS) Mkdir(p string, perm uint32) error {
	_, err := f.mknode(p, ModeDir|(perm&07777), "")
	return err
}

// Symlink creates a symbolic link.
func (f *FS) Symlink(target, p string) error {
	_, err := f.mknode(p, ModeLink|0777, target)
	return err
}

// CanonicalPath returns p with the stored letter case of every component
// (Windows asks for this on a case-insensitive file system).
func (f *FS) CanonicalPath(p string) (string, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	n, err := f.lookupLocked(p)
	if err != nil {
		return "", err
	}
	return f.pathOfLocked(n), nil
}

// Readlink returns a link target.
func (f *FS) Readlink(p string) (string, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	n, err := f.lookupLocked(p)
	if err != nil {
		return "", err
	}
	if !n.IsLink() {
		return "", ErrInval
	}
	return n.Target, nil
}

// Create creates and opens a regular file.
func (f *FS) Create(p string, perm uint32, flags int) (uint64, error) {
	n, err := f.mknode(p, ModeReg|(perm&07777), "")
	if err != nil {
		return 0, err
	}
	return f.newHandle(n, flags, p), nil
}

// Open opens an existing file. truncate implements O_TRUNC.
func (f *FS) Open(p string, flags int, truncate bool) (uint64, error) {
	f.mu.RLock()
	n, err := f.lookupLocked(p)
	f.mu.RUnlock()
	if err != nil {
		return 0, err
	}
	if n.IsDir() {
		return f.newHandle(n, flags, p), nil
	}
	if truncate {
		if err := f.truncateNode(n, 0); err != nil {
			return 0, err
		}
	}
	fh := f.newHandle(n, flags, p)
	if !truncate {
		f.tr.onOpen(traceKeyFor(p))
	}
	return fh, nil
}

func (f *FS) newHandle(n *Node, flags int, p string) uint64 {
	t := f.Tuning()
	h := &Handle{node: n, flags: flags, window: t.ReadAheadMin, nextOff: -1, traceKey: traceKeyFor(p)}
	f.hmu.Lock()
	defer f.hmu.Unlock()
	fh := f.nextFH
	f.nextFH++
	f.handles[fh] = h
	return fh
}

func (f *FS) handle(fh uint64) (*Handle, error) {
	f.hmu.Lock()
	defer f.hmu.Unlock()
	h, ok := f.handles[fh]
	if !ok {
		return nil, ErrBadFH
	}
	return h, nil
}

// Release closes a handle. Dirty data keeps being uploaded in background.
func (f *FS) Release(fh uint64) error {
	f.hmu.Lock()
	h, ok := f.handles[fh]
	delete(f.handles, fh)
	f.hmu.Unlock()
	if !ok {
		return ErrBadFH
	}
	f.persistAttrIfClean(h.node)
	return nil
}

// ReadDir lists a directory.
func (f *FS) ReadDir(p string) ([]DirEntry, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	n, err := f.lookupLocked(p)
	if err != nil {
		return nil, err
	}
	if !n.IsDir() {
		return nil, ErrNotDir
	}
	out := make([]DirEntry, 0, len(n.children))
	for _, ino := range n.children {
		c := f.st.Nodes[ino]
		if c == nil {
			continue
		}
		out = append(out, DirEntry{Name: c.Name, Attr: attrOf(c)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Unlink removes a file or symlink.
func (f *FS) Unlink(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.lookupLocked(p)
	if err != nil {
		return err
	}
	if n.IsDir() {
		return ErrIsDir
	}
	return f.removeLocked(n)
}

// Rmdir removes an empty directory.
func (f *FS) Rmdir(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.lookupLocked(p)
	if err != nil {
		return err
	}
	if !n.IsDir() {
		return ErrNotDir
	}
	if n.Ino == RootIno {
		return ErrInval
	}
	if len(n.children) > 0 {
		return ErrNotEmpty
	}
	return f.removeLocked(n)
}

func (f *FS) removeLocked(n *Node) error {
	n.deleted.Store(true)
	if p := f.st.Nodes[n.Parent]; p != nil {
		p.Mtime = time.Now().UnixNano()
	}
	return f.applyLog(&op{T: "del", Ino: n.Ino})
}

// Rename moves a node, replacing a compatible destination.
func (f *FS) Rename(oldp, newp string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.lookupLocked(oldp)
	if err != nil {
		return err
	}
	if n.Ino == RootIno {
		return ErrInval
	}
	dir, name, err := f.parentLocked(newp)
	if err != nil {
		return err
	}
	// refuse to move a directory below itself
	for a := dir; ; a = f.st.Nodes[a.Parent] {
		if a.Ino == n.Ino {
			return ErrInval
		}
		if a.Ino == RootIno {
			break
		}
	}
	if ino, ok := dir.children[fold(name)]; ok && ino != n.Ino {
		dst := f.st.Nodes[ino]
		switch {
		case dst.IsDir() && !n.IsDir():
			return ErrIsDir
		case !dst.IsDir() && n.IsDir():
			return ErrNotDir
		case dst.IsDir() && len(dst.children) > 0:
			return ErrNotEmpty
		}
		if err := f.removeLocked(dst); err != nil {
			return err
		}
	}
	now := time.Now().UnixNano()
	c := n.attrCopy()
	c.Parent, c.Name, c.Ctime = dir.Ino, name, now
	if old := f.st.Nodes[n.Parent]; old != nil {
		old.Mtime = now
	}
	dir.Mtime = now
	return f.applyLog(&op{T: "node", N: c})
}

// Utimens sets access and modification times (unix nanos; <0 = unchanged).
func (f *FS) Utimens(p string, atime, mtime int64) error {
	return f.setattr(p, func(c *Node) {
		if atime >= 0 {
			c.Atime = atime
		}
		if mtime >= 0 {
			c.Mtime = mtime
		}
	})
}

// Setcrtime sets the creation time.
func (f *FS) Setcrtime(p string, t int64) error {
	return f.setattr(p, func(c *Node) { c.Btime = t })
}

// Chflags sets Windows file attributes.
func (f *FS) Chflags(p string, flags uint32) error {
	return f.setattr(p, func(c *Node) {
		dir := c.Flags & 0x10
		c.Flags = flags&^0x10 | dir
	})
}

// Chmod changes permission bits.
func (f *FS) Chmod(p string, mode uint32) error {
	return f.setattr(p, func(c *Node) { c.Mode = c.Mode&ModeTypeMask | mode&07777 })
}

func (f *FS) setattr(p string, fn func(*Node)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.lookupLocked(p)
	if err != nil {
		return err
	}
	c := n.attrCopy()
	fn(c)
	c.Ctime = time.Now().UnixNano()
	return f.applyLog(&op{T: "node", N: c})
}

// Truncate changes the size of a file by path.
func (f *FS) Truncate(p string, size int64) error {
	f.mu.RLock()
	n, err := f.lookupLocked(p)
	f.mu.RUnlock()
	if err != nil {
		return err
	}
	return f.truncateNode(n, size)
}

// TruncateFH changes the size of an open file.
func (f *FS) TruncateFH(fh uint64, size int64) error {
	h, err := f.handle(fh)
	if err != nil {
		return err
	}
	return f.truncateNode(h.node, size)
}

func (f *FS) truncateNode(n *Node, size int64) error {
	if size < 0 {
		return ErrInval
	}
	if n.IsDir() {
		return ErrIsDir
	}
	bs := f.layout.BlockSize
	n.mu.Lock()
	defer n.mu.Unlock()
	nb := (size + bs - 1) / bs
	var freed int64
	for idx, db := range n.dirty {
		if idx >= nb {
			delete(n.dirty, idx)
			freed += int64(len(db.data))
		} else if idx == nb-1 {
			if tail := size - idx*bs; tail < int64(len(db.data)) {
				clear(db.data[tail:])
			}
			db.ver++
		}
	}
	f.releaseDirty(freed)
	f.mu.Lock()
	defer f.mu.Unlock()
	if n.Size == size {
		return nil
	}
	c := n.attrCopy()
	c.Size = size
	now := time.Now().UnixNano()
	c.Mtime, c.Ctime = now, now
	return f.applyLog(&op{T: "node", N: c})
}

// persistAttrIfClean journals the in-memory size/mtime of a node once all
// of its data has reached the cloud.
func (f *FS) persistAttrIfClean(n *Node) {
	n.mu.Lock()
	clean := len(n.dirty) == 0
	n.mu.Unlock()
	if !clean || n.deleted.Load() {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if n.deleted.Load() || f.st.Nodes[n.Ino] != n {
		return
	}
	_ = f.applyLog(&op{T: "node", N: n.attrCopy()})
}

// ---------------------------------------------------------------------------
// capacity

// StatFS describes the capacity of the drive.
type StatFS struct {
	Total, Free, Used int64
	Files             uint64
}

// Statfs reports the real capacity of all accounts of the drive.
func (f *FS) Statfs() StatFS {
	go f.pool.RefreshUsage(f.ctx, false)
	u := f.pool.Total()
	f.mu.RLock()
	files := uint64(len(f.st.Nodes))
	f.mu.RUnlock()
	return StatFS{Total: u.Total, Free: u.Free, Used: u.Used, Files: files}
}

// ---------------------------------------------------------------------------
// shutdown

// Sync uploads all dirty data and persists metadata locally and in the cloud.
func (f *FS) Sync(ctx context.Context) error {
	if err := f.flushAll(ctx, true); err != nil {
		return err
	}
	f.mu.Lock()
	for _, n := range f.st.Nodes {
		if !n.IsDir() && !n.IsLink() {
			_ = f.applyLog(&op{T: "node", N: n.attrCopy()})
		}
	}
	f.mu.Unlock()
	if err := f.j.sync(); err != nil {
		return err
	}
	return f.snapshot(ctx, true)
}

// Close flushes everything and stops background work. Data that cannot be
// uploaded (e.g. no network) is reported as an error; the file system then
// stays usable so the caller can retry instead of losing data.
func (f *FS) Close(ctx context.Context) error {
	if err := f.Sync(ctx); err != nil {
		return err
	}
	if !f.closed.CompareAndSwap(false, true) {
		return nil
	}
	f.cancel()
	f.dlSem.cond.Broadcast()
	f.pfSem.cond.Broadcast()
	f.upSem.cond.Broadcast()
	f.pk.stop()
	f.wg.Wait()
	return f.j.close()
}

// DirtyBytes reports how much written data is still only in RAM.
func (f *FS) DirtyBytes() int64 {
	f.dmu.Lock()
	defer f.dmu.Unlock()
	return f.dirtyBytes
}

// Paths returns all regular file paths below prefix (for game library views).
func (f *FS) Paths(prefix string) []string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	root, err := f.lookupLocked(prefix)
	if err != nil {
		return nil
	}
	var out []string
	var walk func(n *Node, p string)
	walk = func(n *Node, p string) {
		if !n.IsDir() {
			out = append(out, p)
			return
		}
		for _, ino := range n.children {
			if c := f.st.Nodes[ino]; c != nil {
				walk(c, path.Join(p, c.Name))
			}
		}
	}
	walk(root, "/"+strings.Join(splitPath(prefix), "/"))
	return out
}

// ---------------------------------------------------------------------------

type semaphore struct {
	mu    sync.Mutex
	cond  *sync.Cond
	limit int
	used  int
}

func newSemaphore(n int) *semaphore {
	s := &semaphore{limit: n}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *semaphore) acquire(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.used >= s.limit {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.cond.Wait()
	}
	s.used++
	return nil
}

func (s *semaphore) tryAcquire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used >= s.limit {
		return false
	}
	s.used++
	return true
}

func (s *semaphore) release() {
	s.mu.Lock()
	s.used--
	s.mu.Unlock()
	s.cond.Signal()
}

func (s *semaphore) setLimit(n int) {
	s.mu.Lock()
	s.limit = max(1, n)
	s.mu.Unlock()
	s.cond.Broadcast()
}
