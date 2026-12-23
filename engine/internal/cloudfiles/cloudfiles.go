// Package cloudfiles shows the files that already exist in each cloud
// account (uploaded with the provider's website or apps, not by AllCloud)
// under the folder "Cloud Files" of a drive.
//
// Data is read with ranged requests straight from the provider into a RAM
// cache; new files are streamed to the provider while they are written.
// Nothing is written to local disk.
package cloudfiles

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BxiiDN/AllClouds/engine/internal/blockfs"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/operations"
)

// Folder is the name of the folder at the drive root.
const Folder = "Cloud Files"

// HandleBit marks file handles that belong to this package.
const HandleBit = uint64(1) << 62

// ErrCrossDevice is returned for a move between accounts (Windows then
// copies and deletes).
var ErrCrossDevice = errors.New("move between different cloud accounts")

// ErrReadOnly is returned for an operation that is not possible here.
var ErrReadOnly = errors.New("operation not supported for files in Cloud Files")

// hiddenRoot is AllCloud's own storage folder in every account.
const hiddenRoot = "AllCloud"

const (
	pieceSize   = 1 << 20
	cacheBytes  = 192 << 20
	dirTTL      = 20 * time.Second
	maxAhead    = 16 << 20
	reorderMax  = 96 << 20
	modifyLimit = 512 << 20
)

// Account is one cloud account shown in Cloud Files.
type Account struct {
	Name string       // folder name (unique, valid on Windows)
	Root func() fs.Fs // the account's root, or nil while offline
}

type entry struct {
	name  string
	dir   bool
	size  int64
	mtime time.Time
	obj   fs.Object
}

type dirList struct {
	at      time.Time
	entries []entry
}

// FS is the Cloud Files tree of one drive.
type FS struct {
	logf func(string, ...any)
	ctx  context.Context

	mu       sync.Mutex
	accounts []Account
	dirs     map[string]*dirList // key: account index + "\x00" + remote dir
	pending  map[string]*handle  // files being written, by account + remote
	handles  map[uint64]*handle
	nextFH   uint64

	cache *pieceCache
}

// New creates the tree.
func New(ctx context.Context, accounts []Account, logf func(string, ...any)) *FS {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &FS{logf: logf, ctx: ctx, accounts: accounts, dirs: map[string]*dirList{},
		pending: map[string]*handle{}, handles: map[uint64]*handle{}, nextFH: 1, cache: newPieceCache(cacheBytes)}
}

// Split reports whether p (a drive path) is inside Cloud Files and returns
// the part after "/Cloud Files".
func Split(p string) (string, bool) {
	p = strings.ReplaceAll(p, "\\", "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) < len(Folder)+1 || !strings.EqualFold(p[1:1+len(Folder)], Folder) {
		return "", false
	}
	rest := p[1+len(Folder):]
	if rest != "" && rest[0] != '/' {
		return "", false
	}
	return rest, true
}

// IsHandle reports whether fh belongs to Cloud Files.
func IsHandle(fh uint64) bool { return fh != ^uint64(0) && fh&HandleBit != 0 }

// sanitize makes an account label usable as a Windows folder name.
func sanitize(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`\/:*?"<>|`, r) {
			return '_'
		}
		return r
	}, strings.TrimSpace(s))
	s = strings.TrimRight(s, ". ")
	if s == "" {
		s = "Account"
	}
	return s
}

// MakeNames returns unique folder names for account labels.
func MakeNames(labels []string) []string {
	out := make([]string, len(labels))
	used := map[string]int{}
	for i, l := range labels {
		n := sanitize(l)
		k := strings.ToUpper(n)
		used[k]++
		if used[k] > 1 {
			n = fmt.Sprintf("%s (%d)", n, used[k])
		}
		out[i] = n
	}
	return out
}

// resolved is a path inside one account.
type resolved struct {
	acct   int
	remote string // path in the account, "" = account root
}

// split resolves "/Account/dir/file" (case-insensitive account name).
func (c *FS) split(rel string) (resolved, bool, error) {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		return resolved{}, true, nil // Cloud Files itself
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, a := range c.accounts {
		if strings.EqualFold(a.Name, parts[0]) {
			return resolved{acct: i, remote: strings.Join(parts[1:], "/")}, false, nil
		}
	}
	return resolved{}, false, blockfs.ErrNoEnt
}

func (c *FS) rootFs(acct int) (fs.Fs, error) {
	c.mu.Lock()
	a := c.accounts[acct]
	c.mu.Unlock()
	if a.Root == nil {
		return nil, blockfs.ErrIO
	}
	f := a.Root()
	if f == nil {
		return nil, blockfs.ErrIO
	}
	return f, nil
}

func dirKey(acct int, dir string) string { return fmt.Sprintf("%d\x00%s", acct, dir) }

// list returns the entries of a directory (cached for a short time).
func (c *FS) list(acct int, dir string) ([]entry, error) {
	key := dirKey(acct, dir)
	c.mu.Lock()
	if d, ok := c.dirs[key]; ok && time.Since(d.at) < dirTTL {
		c.mu.Unlock()
		return d.entries, nil
	}
	c.mu.Unlock()
	f, err := c.rootFs(acct)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Minute)
	defer cancel()
	ents, err := f.List(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, blockfs.ErrNoEnt
	}
	if err != nil {
		c.logf("cloudfiles: listing %q: %v", dir, err)
		return nil, blockfs.ErrIO
	}
	out := make([]entry, 0, len(ents))
	for _, e := range ents {
		name := path.Base(e.Remote())
		if dir == "" && strings.EqualFold(name, hiddenRoot) {
			continue // AllCloud's own block storage is shown as the drive itself
		}
		switch x := e.(type) {
		case fs.Object:
			out = append(out, entry{name: name, size: x.Size(), mtime: x.ModTime(ctx), obj: x})
		case fs.Directory:
			out = append(out, entry{name: name, dir: true, mtime: x.ModTime(ctx)})
		}
	}
	c.mu.Lock()
	c.dirs[key] = &dirList{at: time.Now(), entries: out}
	c.mu.Unlock()
	return out, nil
}

func (c *FS) invalidate(acct int, dir string) {
	c.mu.Lock()
	delete(c.dirs, dirKey(acct, dir))
	c.mu.Unlock()
}

func parentOf(remote string) (string, string) {
	i := strings.LastIndex(remote, "/")
	if i < 0 {
		return "", remote
	}
	return remote[:i], remote[i+1:]
}

// lookup finds an entry case-insensitively (exact case wins).
func (c *FS) lookup(acct int, remote string) (entry, error) {
	if remote == "" {
		return entry{name: "", dir: true}, nil
	}
	dir, name := parentOf(remote)
	if dir == "" && strings.EqualFold(name, hiddenRoot) {
		return entry{}, blockfs.ErrNoEnt
	}
	c.mu.Lock()
	if h, ok := c.pending[pendingKey(acct, remote)]; ok {
		e := entry{name: name, size: h.size(), mtime: time.Now()}
		c.mu.Unlock()
		return e, nil
	}
	c.mu.Unlock()
	if dir != "" {
		pe, err := c.lookup(acct, dir)
		if err != nil {
			return entry{}, err
		}
		if !pe.dir {
			return entry{}, blockfs.ErrNotDir
		}
		dir = c.canonical(acct, dir)
	}
	ents, err := c.list(acct, dir)
	if err != nil {
		return entry{}, err
	}
	var found *entry
	for i := range ents {
		if ents[i].name == name {
			return ents[i], nil
		}
		if found == nil && strings.EqualFold(ents[i].name, name) {
			found = &ents[i]
		}
	}
	if found != nil {
		return *found, nil
	}
	return entry{}, blockfs.ErrNoEnt
}

// canonical returns remote with the stored letter case of each component.
func (c *FS) canonical(acct int, remote string) string {
	if remote == "" {
		return ""
	}
	parts := strings.Split(remote, "/")
	cur := ""
	for _, p := range parts {
		ents, err := c.list(acct, cur)
		name := p
		if err == nil {
			for _, e := range ents {
				if e.name == p {
					name = p
					break
				}
				if strings.EqualFold(e.name, p) {
					name = e.name
				}
			}
		}
		cur = path.Join(cur, name)
	}
	return cur
}

func attrOf(e entry, ino uint64) blockfs.Attr {
	ns := e.mtime.UnixNano()
	if e.mtime.IsZero() {
		ns = time.Now().UnixNano()
	}
	a := blockfs.Attr{Ino: ino, Mode: blockfs.ModeReg | 0666, Size: e.size, Atime: ns, Mtime: ns, Ctime: ns, Btime: ns,
		Flags: 0x20, Nlink: 1}
	if e.dir {
		a.Mode, a.Size, a.Flags, a.Nlink = blockfs.ModeDir|0777, 0, 0x10, 2
	}
	return a
}

// Getattr returns the attributes of a path below Cloud Files.
func (c *FS) Getattr(rel string) (blockfs.Attr, error) {
	r, top, err := c.split(rel)
	if err != nil {
		return blockfs.Attr{}, err
	}
	if top {
		return attrOf(entry{dir: true}, 0), nil
	}
	e, err := c.lookup(r.acct, r.remote)
	if err != nil {
		return blockfs.Attr{}, err
	}
	return attrOf(e, 0), nil
}

// CanonicalPath returns rel with the stored letter case.
func (c *FS) CanonicalPath(rel string) (string, error) {
	r, top, err := c.split(rel)
	if err != nil {
		return "", err
	}
	if top {
		return "/" + Folder, nil
	}
	if _, err := c.lookup(r.acct, r.remote); err != nil {
		return "", err
	}
	c.mu.Lock()
	name := c.accounts[r.acct].Name
	c.mu.Unlock()
	p := "/" + Folder + "/" + name
	if r.remote != "" {
		p += "/" + c.canonical(r.acct, r.remote)
	}
	return p, nil
}

// ReadDir lists a directory below Cloud Files.
func (c *FS) ReadDir(rel string) ([]blockfs.DirEntry, error) {
	r, top, err := c.split(rel)
	if err != nil {
		return nil, err
	}
	if top {
		c.mu.Lock()
		defer c.mu.Unlock()
		out := make([]blockfs.DirEntry, 0, len(c.accounts))
		for _, a := range c.accounts {
			out = append(out, blockfs.DirEntry{Name: a.Name, Attr: attrOf(entry{dir: true}, 0)})
		}
		return out, nil
	}
	e, err := c.lookup(r.acct, r.remote)
	if err != nil {
		return nil, err
	}
	if !e.dir {
		return nil, blockfs.ErrNotDir
	}
	dir := c.canonical(r.acct, r.remote)
	ents, err := c.list(r.acct, dir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]blockfs.DirEntry, 0, len(ents))
	for _, x := range ents {
		seen[x.name] = true
		out = append(out, blockfs.DirEntry{Name: x.name, Attr: attrOf(x, 0)})
	}
	c.mu.Lock()
	for k, h := range c.pending {
		if h.acct == r.acct && path.Dir("/"+h.remote) == path.Clean("/"+dir) {
			_, name := parentOf(h.remote)
			if !seen[name] {
				out = append(out, blockfs.DirEntry{Name: name, Attr: attrOf(entry{name: name, size: h.size(), mtime: time.Now()}, 0)})
			}
		}
		_ = k
	}
	c.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ---------------------------------------------------------------------------
// namespace changes

// Mkdir creates a folder.
func (c *FS) Mkdir(rel string) error {
	r, top, err := c.split(rel)
	if err != nil {
		return err
	}
	if top || r.remote == "" {
		return blockfs.ErrExist
	}
	if _, err := c.lookup(r.acct, r.remote); err == nil {
		return blockfs.ErrExist
	}
	dir, name := parentOf(r.remote)
	dir = c.canonical(r.acct, dir)
	if dir == "" && strings.EqualFold(name, hiddenRoot) {
		return blockfs.ErrExist
	}
	f, err := c.rootFs(r.acct)
	if err != nil {
		return err
	}
	if err := f.Mkdir(c.ctx, path.Join(dir, name)); err != nil {
		c.logf("cloudfiles: mkdir: %v", err)
		return blockfs.ErrIO
	}
	c.invalidate(r.acct, dir)
	return nil
}

// Remove deletes a file (dir=false) or an empty folder (dir=true).
func (c *FS) Remove(rel string, dir bool) error {
	r, top, err := c.split(rel)
	if err != nil {
		return err
	}
	if top || r.remote == "" {
		return ErrReadOnly
	}
	e, err := c.lookup(r.acct, r.remote)
	if err != nil {
		return err
	}
	remote := c.canonical(r.acct, r.remote)
	parent, _ := parentOf(remote)
	f, err := c.rootFs(r.acct)
	if err != nil {
		return err
	}
	if dir {
		if !e.dir {
			return blockfs.ErrNotDir
		}
		ents, err := c.list(r.acct, remote)
		if err != nil {
			return err
		}
		if len(ents) > 0 {
			return blockfs.ErrNotEmpty
		}
		if err := f.Rmdir(c.ctx, remote); err != nil {
			c.logf("cloudfiles: rmdir: %v", err)
			return blockfs.ErrIO
		}
	} else {
		if e.dir {
			return blockfs.ErrIsDir
		}
		if e.obj == nil {
			return blockfs.ErrIO
		}
		if err := e.obj.Remove(c.ctx); err != nil && !errors.Is(err, fs.ErrorObjectNotFound) {
			c.logf("cloudfiles: delete: %v", err)
			return blockfs.ErrIO
		}
		c.cache.dropObject(objKey(r.acct, remote))
	}
	c.invalidate(r.acct, parent)
	c.invalidate(r.acct, remote)
	return nil
}

// Rename moves a file or folder inside one account.
func (c *FS) Rename(oldRel, newRel string) error {
	a, top1, err := c.split(oldRel)
	if err != nil {
		return err
	}
	b, top2, err := c.split(newRel)
	if err != nil {
		return err
	}
	if top1 || top2 || a.remote == "" || b.remote == "" {
		return ErrReadOnly
	}
	if a.acct != b.acct {
		return ErrCrossDevice
	}
	e, err := c.lookup(a.acct, a.remote)
	if err != nil {
		return err
	}
	f, err := c.rootFs(a.acct)
	if err != nil {
		return err
	}
	src := c.canonical(a.acct, a.remote)
	ndir, nname := parentOf(b.remote)
	ndir = c.canonical(b.acct, ndir)
	dst := path.Join(ndir, nname)
	if ndir == "" && strings.EqualFold(nname, hiddenRoot) {
		return blockfs.ErrExist
	}
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Minute)
	defer cancel()
	if e.dir {
		dm := f.Features().DirMove
		if dm == nil {
			return ErrCrossDevice // Windows falls back to copy + delete
		}
		if err := dm(ctx, f, src, dst); err != nil {
			c.logf("cloudfiles: move folder: %v", err)
			return blockfs.ErrIO
		}
	} else {
		if e.obj == nil {
			return blockfs.ErrIO
		}
		if old, err := c.lookup(b.acct, dst); err == nil && !old.dir && old.obj != nil && !strings.EqualFold(src, dst) {
			_ = old.obj.Remove(ctx)
		}
		if _, err := operations.Move(ctx, f, nil, dst, e.obj); err != nil {
			c.logf("cloudfiles: move: %v", err)
			return blockfs.ErrIO
		}
		c.cache.dropObject(objKey(a.acct, src))
	}
	op, _ := parentOf(src)
	c.invalidate(a.acct, op)
	c.invalidate(a.acct, ndir)
	c.invalidate(a.acct, src)
	return nil
}

// ---------------------------------------------------------------------------
// open files

type handle struct {
	c      *FS
	acct   int
	remote string // canonical remote path
	obj    fs.Object

	mu      sync.Mutex
	nextOff int64 // read-ahead detection
	ahead   int64

	w *writer // non-nil once opened for writing
}

func (h *handle) size() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.w != nil {
		return h.w.size()
	}
	if h.obj != nil {
		return h.obj.Size()
	}
	return 0
}

func pendingKey(acct int, remote string) string {
	return fmt.Sprintf("%d\x00%s", acct, strings.ToUpper(remote))
}

func (c *FS) newHandle(h *handle) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	fh := c.nextFH | HandleBit
	c.nextFH++
	c.handles[fh] = h
	return fh
}

func (c *FS) handle(fh uint64) (*handle, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.handles[fh]
	if !ok {
		return nil, blockfs.ErrBadFH
	}
	return h, nil
}

// Open opens an existing file (or folder).
func (c *FS) Open(rel string, write, truncate bool) (uint64, error) {
	r, top, err := c.split(rel)
	if err != nil {
		return 0, err
	}
	if top || r.remote == "" {
		return c.newHandle(&handle{c: c, acct: r.acct}), nil
	}
	e, err := c.lookup(r.acct, r.remote)
	if err != nil {
		return 0, err
	}
	h := &handle{c: c, acct: r.acct, remote: c.canonical(r.acct, r.remote), obj: e.obj}
	if !e.dir && (write || truncate) {
		h.w = newWriter(h, truncate)
	}
	return c.newHandle(h), nil
}

// Create creates a new file that is uploaded while it is written.
func (c *FS) Create(rel string) (uint64, error) {
	r, top, err := c.split(rel)
	if err != nil {
		return 0, err
	}
	if top || r.remote == "" {
		return 0, ErrReadOnly
	}
	dir, name := parentOf(r.remote)
	if dir == "" && strings.EqualFold(name, hiddenRoot) {
		return 0, blockfs.ErrExist
	}
	if dir != "" {
		pe, err := c.lookup(r.acct, dir)
		if err != nil {
			return 0, err
		}
		if !pe.dir {
			return 0, blockfs.ErrNotDir
		}
	}
	existing, lerr := c.lookup(r.acct, r.remote)
	if lerr == nil && existing.dir {
		return 0, blockfs.ErrIsDir
	}
	h := &handle{c: c, acct: r.acct, remote: path.Join(c.canonical(r.acct, dir), name), obj: existing.obj}
	h.w = newWriter(h, true)
	fh := c.newHandle(h)
	c.mu.Lock()
	c.pending[pendingKey(h.acct, h.remote)] = h
	c.mu.Unlock()
	return fh, nil
}

// GetattrFH returns the attributes of an open file.
func (c *FS) GetattrFH(fh uint64) (blockfs.Attr, error) {
	h, err := c.handle(fh)
	if err != nil {
		return blockfs.Attr{}, err
	}
	if h.remote == "" && h.obj == nil && h.w == nil {
		return attrOf(entry{dir: true}, 0), nil
	}
	_, name := parentOf(h.remote)
	e := entry{name: name, size: h.size(), mtime: time.Now()}
	if h.obj != nil && h.w == nil {
		e.mtime = h.obj.ModTime(c.ctx)
	}
	return attrOf(e, 0), nil
}

// Read reads from an open file.
func (c *FS) Read(fh uint64, p []byte, off int64) (int, error) {
	h, err := c.handle(fh)
	if err != nil {
		return 0, err
	}
	h.mu.Lock()
	if h.w != nil {
		n, err := h.w.readAt(p, off)
		h.mu.Unlock()
		return n, err
	}
	h.mu.Unlock()
	if h.obj == nil {
		return 0, nil
	}
	size := h.obj.Size()
	if off >= size || len(p) == 0 {
		return 0, nil
	}
	if rem := size - off; int64(len(p)) > rem {
		p = p[:rem]
	}
	h.mu.Lock()
	if off == h.nextOff {
		h.ahead = min(max(h.ahead*2, 2*pieceSize), maxAhead)
	} else {
		h.ahead = 0
	}
	h.nextOff = off + int64(len(p))
	ahead := h.ahead
	h.mu.Unlock()
	if err := c.readObject(h, p, off, ahead); err != nil {
		return 0, err
	}
	return len(p), nil
}

func objKey(acct int, remote string) string { return fmt.Sprintf("%d\x00%s", acct, remote) }

// readObject fills p from the RAM cache, downloading missing pieces with
// one ranged request (plus read-ahead on sequential access).
func (c *FS) readObject(h *handle, p []byte, off, ahead int64) error {
	key := objKey(h.acct, h.remote)
	size := h.obj.Size()
	ver := h.obj.ModTime(c.ctx).UnixNano() ^ size
	first := off / pieceSize
	last := (off + int64(len(p)) - 1) / pieceSize
	missing := int64(-1)
	for i := first; i <= last; i++ {
		if !c.cache.has(key, ver, i) {
			missing = i
			break
		}
	}
	if missing >= 0 {
		start := missing * pieceSize
		end := max((last+1)*pieceSize, off+int64(len(p))+ahead)
		end = min((end+pieceSize-1)/pieceSize*pieceSize, size) // whole pieces only
		if err := c.fetch(h, key, ver, start, end); err != nil {
			return err
		}
	}
	pos := off
	out := p
	for len(out) > 0 {
		i := pos / pieceSize
		data, ok := c.cache.get(key, ver, i)
		if !ok {
			if err := c.fetch(h, key, ver, i*pieceSize, min((i+1)*pieceSize, size)); err != nil {
				return err
			}
			if data, ok = c.cache.get(key, ver, i); !ok {
				return blockfs.ErrIO
			}
		}
		in := pos - i*pieceSize
		if in >= int64(len(data)) { // incomplete piece: fetch it again
			c.cache.drop(key, ver, i)
			if err := c.fetch(h, key, ver, i*pieceSize, min((i+1)*pieceSize, size)); err != nil {
				return err
			}
			if data, ok = c.cache.get(key, ver, i); !ok || in >= int64(len(data)) {
				return blockfs.ErrIO
			}
		}
		n := copy(out, data[in:])
		out = out[n:]
		pos += int64(n)
	}
	return nil
}

func (c *FS) fetch(h *handle, key string, ver, start, end int64) error {
	var lastErr error
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(min(time.Duration(attempt)*time.Second, 30*time.Second)):
			case <-c.ctx.Done():
				return blockfs.ErrClosed
			}
			if attempt%10 == 0 {
				c.logf("cloudfiles: still waiting for %s: %v", h.remote, lastErr)
			}
		}
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Minute)
		rc, err := h.obj.Open(ctx, &fs.RangeOption{Start: start, End: end - 1})
		if err != nil {
			cancel()
			if errors.Is(err, fs.ErrorObjectNotFound) {
				return blockfs.ErrNoEnt
			}
			lastErr = err
			continue
		}
		buf := make([]byte, end-start)
		_, err = io.ReadFull(rc, buf)
		rc.Close()
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		for i := start / pieceSize; i*pieceSize < end; i++ {
			s := i*pieceSize - start
			e := min(s+pieceSize, int64(len(buf)))
			c.cache.put(key, ver, i, buf[s:e:e])
		}
		return nil
	}
}

// Write writes to a file opened for writing.
func (c *FS) Write(fh uint64, p []byte, off int64) (int, error) {
	h, err := c.handle(fh)
	if err != nil {
		return 0, err
	}
	h.mu.Lock()
	w := h.w
	h.mu.Unlock()
	if w == nil {
		return 0, ErrReadOnly
	}
	return w.writeAt(p, off)
}

// Truncate changes the size of an open file.
func (c *FS) Truncate(fh uint64, size int64) error {
	h, err := c.handle(fh)
	if err != nil {
		return err
	}
	h.mu.Lock()
	if h.w == nil {
		h.w = newWriter(h, false)
	}
	w := h.w
	h.mu.Unlock()
	return w.truncate(size)
}

// TruncatePath truncates a file by path (opens it briefly).
func (c *FS) TruncatePath(rel string, size int64) error {
	fh, err := c.Open(rel, true, size == 0)
	if err != nil {
		return err
	}
	terr := c.Truncate(fh, size)
	rerr := c.Release(fh)
	if terr != nil {
		return terr
	}
	return rerr
}

// Release closes a handle; a written file is committed to the cloud here.
func (c *FS) Release(fh uint64) error {
	c.mu.Lock()
	h, ok := c.handles[fh]
	delete(c.handles, fh)
	c.mu.Unlock()
	if !ok {
		return blockfs.ErrBadFH
	}
	h.mu.Lock()
	w := h.w
	h.mu.Unlock()
	if w == nil {
		return nil
	}
	err := w.finish()
	c.mu.Lock()
	if c.pending[pendingKey(h.acct, h.remote)] == h {
		delete(c.pending, pendingKey(h.acct, h.remote))
	}
	c.mu.Unlock()
	dir, _ := parentOf(h.remote)
	c.invalidate(h.acct, dir)
	c.cache.dropObject(objKey(h.acct, h.remote))
	return err
}

// ---------------------------------------------------------------------------
// writer: streams sequential data to the provider while it arrives, with a
// RAM reorder buffer for writes that arrive slightly out of order (the
// Windows cache manager writes in parallel). Files that are modified in
// place are rewritten from a RAM copy (up to 512 MiB).

type writer struct {
	h *handle

	mu      sync.Mutex
	cond    *sync.Cond
	started bool
	failed  error

	// streaming
	pw       *io.PipeWriter
	next     int64            // bytes already sent to the provider
	pend     map[int64][]byte // out-of-order chunks waiting for the gap
	pendSize int64
	pushing  bool  // one goroutine at a time feeds the upload, in order
	final    int64 // size set by truncate (-1 if none)
	done     chan error

	// rewrite of an existing file
	mem   []byte
	dirty bool
	load  bool // mem must be loaded from the existing object first
}

func newWriter(h *handle, truncate bool) *writer {
	w := &writer{h: h, pend: map[int64][]byte{}, final: -1}
	w.cond = sync.NewCond(&w.mu)
	if !truncate && h.obj != nil {
		w.load = true // only loaded if the file is actually changed
	}
	return w
}

func (w *writer) size() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mem != nil {
		return int64(len(w.mem))
	}
	if w.load && w.h.obj != nil {
		return w.h.obj.Size()
	}
	s := w.next
	for off, b := range w.pend {
		s = max(s, off+int64(len(b)))
	}
	return max(s, w.final)
}

// toMemory switches to the RAM copy mode (caller holds w.mu).
func (w *writer) toMemory() error {
	if w.mem != nil {
		return nil
	}
	if w.started {
		return ErrReadOnly // already streaming: random rewrites are not possible
	}
	if w.load && w.h.obj != nil {
		size := w.h.obj.Size()
		if size > modifyLimit {
			return ErrReadOnly
		}
		buf := make([]byte, size)
		w.mu.Unlock()
		err := w.h.c.readObject(w.h, buf, 0, 0)
		w.mu.Lock()
		if size > 0 && err != nil {
			return err
		}
		w.mem = buf
	} else {
		w.mem = []byte{}
	}
	w.load = false
	return nil
}

func (w *writer) start() {
	pr, pw := io.Pipe()
	w.pw = pw
	w.started = true
	w.done = make(chan error, 1)
	h := w.h
	go func() {
		f, err := h.c.rootFs(h.acct)
		if err == nil {
			info := object.NewStaticObjectInfo(h.remote, time.Now(), -1, true, nil, f)
			var o fs.Object
			if h.obj != nil {
				err = h.obj.Update(h.c.ctx, pr, info)
				o = h.obj
			} else {
				o, err = f.Put(h.c.ctx, pr, info)
			}
			if err == nil {
				h.mu.Lock()
				h.obj = o
				h.mu.Unlock()
			}
		}
		_ = pr.CloseWithError(err)
		w.done <- err
	}()
}

// push sends contiguous pending data to the upload, in order. Caller holds
// w.mu and has set w.pushing; w.mu is released while the pipe blocks.
func (w *writer) push() error {
	for {
		b, ok := w.pend[w.next]
		if !ok {
			return nil
		}
		delete(w.pend, w.next)
		w.pendSize -= int64(len(b))
		w.next += int64(len(b))
		w.mu.Unlock()
		_, err := w.pw.Write(b)
		w.mu.Lock()
		w.cond.Broadcast()
		if err != nil {
			w.failed = err
			return err
		}
	}
}

func (w *writer) pushLocked() error {
	if w.pushing {
		return nil // the active pusher picks the new data up
	}
	w.pushing = true
	err := w.push()
	w.pushing = false
	w.cond.Broadcast()
	return err
}

func (w *writer) writeAt(p []byte, off int64) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed != nil {
		return 0, blockfs.ErrIO
	}
	if w.load || w.mem != nil {
		if err := w.toMemory(); err != nil {
			return 0, err
		}
		end := off + int64(len(p))
		if end > modifyLimit {
			return 0, ErrReadOnly
		}
		if end > int64(len(w.mem)) {
			w.mem = append(w.mem, make([]byte, end-int64(len(w.mem)))...)
		}
		copy(w.mem[off:], p)
		w.dirty = true
		return len(p), nil
	}
	if off < w.next {
		// rewriting data that was already uploaded is not possible
		if off+int64(len(p)) <= w.next {
			return len(p), nil // identical re-write of the same range (cache flush)
		}
		cut := w.next - off
		p, off = p[cut:], w.next
	}
	if !w.started {
		w.start()
	}
	// bound the RAM used by data that is not yet uploaded; the chunk that
	// fills the gap is always admitted so the upload can make progress
	for w.failed == nil && w.pendSize+int64(len(p)) > reorderMax && !(off == w.next && !w.pushing) {
		w.cond.Wait()
	}
	if w.failed != nil {
		return 0, blockfs.ErrIO
	}
	w.pend[off] = append([]byte(nil), p...)
	w.pendSize += int64(len(p))
	if err := w.pushLocked(); err != nil {
		return 0, blockfs.ErrIO
	}
	return len(p), nil
}

func (w *writer) readAt(p []byte, off int64) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mem != nil {
		if off >= int64(len(w.mem)) {
			return 0, nil
		}
		return copy(p, w.mem[off:]), nil
	}
	if w.load && w.h.obj != nil {
		size := w.h.obj.Size()
		if off >= size {
			return 0, nil
		}
		if rem := size - off; int64(len(p)) > rem {
			p = p[:rem]
		}
		w.mu.Unlock()
		err := w.h.c.readObject(w.h, p, off, 0)
		w.mu.Lock()
		if err != nil {
			return 0, err
		}
		return len(p), nil
	}
	// streaming: data not written yet reads as zeros (Windows may read a page
	// before completing a partial write); uploaded data cannot be read back
	if off < w.next {
		return 0, blockfs.ErrIO
	}
	clear(p)
	for o, b := range w.pend {
		if o < off+int64(len(p)) && o+int64(len(b)) > off {
			s := max(o, off)
			copy(p[s-off:], b[s-o:])
		}
	}
	end := max(w.next, w.final)
	for o, b := range w.pend {
		end = max(end, o+int64(len(b)))
	}
	if off >= end {
		return 0, nil
	}
	return int(min(int64(len(p)), end-off)), nil
}

func (w *writer) truncate(size int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mem != nil || (w.load && !(size == 0)) {
		if w.load && w.h.obj != nil && size == w.h.obj.Size() {
			return nil
		}
		if err := w.toMemory(); err != nil {
			return err
		}
		if size > modifyLimit {
			return ErrReadOnly
		}
		if size < int64(len(w.mem)) {
			w.mem = w.mem[:size]
		} else {
			w.mem = append(w.mem, make([]byte, size-int64(len(w.mem)))...)
		}
		w.dirty = true
		return nil
	}
	w.load = false
	if size < w.next {
		return ErrReadOnly
	}
	w.final = size // preallocation of the final size (Explorer does this)
	return nil
}

// finish completes the upload.
func (w *writer) finish() error {
	w.mu.Lock()
	if w.mem != nil {
		if !w.dirty {
			w.mu.Unlock()
			return nil
		}
		data := w.mem
		w.mu.Unlock()
		f, err := w.h.c.rootFs(w.h.acct)
		if err != nil {
			return err
		}
		info := object.NewStaticObjectInfo(w.h.remote, time.Now(), int64(len(data)), true, nil, f)
		if w.h.obj != nil {
			err = w.h.obj.Update(w.h.c.ctx, bytes.NewReader(data), info)
		} else {
			_, err = f.Put(w.h.c.ctx, bytes.NewReader(data), info)
		}
		if err != nil {
			w.h.c.logf("cloudfiles: upload %s: %v", w.h.remote, err)
			return blockfs.ErrIO
		}
		return nil
	}
	if w.load {
		w.mu.Unlock()
		return nil // opened for writing but nothing changed
	}
	if !w.started {
		w.start() // empty (or only preallocated) new file
	}
	// zero-fill up to a preallocated size that was never written
	if w.final > w.next && len(w.pend) == 0 {
		w.pend[w.next] = make([]byte, w.final-w.next)
		w.pendSize += w.final - w.next
		_ = w.pushLocked()
	}
	if len(w.pend) > 0 && w.failed == nil {
		w.failed = errors.New("file has gaps")
	}
	failed := w.failed
	pw := w.pw
	w.mu.Unlock()
	if failed != nil {
		_ = pw.CloseWithError(failed)
		<-w.done
		w.h.c.logf("cloudfiles: upload %s: %v", w.h.remote, failed)
		return blockfs.ErrIO
	}
	_ = pw.Close()
	if err := <-w.done; err != nil {
		w.h.c.logf("cloudfiles: upload %s: %v", w.h.remote, err)
		return blockfs.ErrIO
	}
	return nil
}

// ---------------------------------------------------------------------------
// RAM piece cache

type pieceID struct {
	key string
	ver int64
	idx int64
}

type pieceCache struct {
	mu    sync.Mutex
	max   int64
	size  int64
	lru   *list.List
	items map[pieceID]*list.Element
}

type pieceItem struct {
	id   pieceID
	data []byte
}

func newPieceCache(max int64) *pieceCache {
	return &pieceCache{max: max, lru: list.New(), items: map[pieceID]*list.Element{}}
}

func (p *pieceCache) has(key string, ver, idx int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.items[pieceID{key, ver, idx}]
	return ok
}

func (p *pieceCache) get(key string, ver, idx int64) ([]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	el, ok := p.items[pieceID{key, ver, idx}]
	if !ok {
		return nil, false
	}
	p.lru.MoveToFront(el)
	return el.Value.(*pieceItem).data, true
}

func (p *pieceCache) put(key string, ver, idx int64, data []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := pieceID{key, ver, idx}
	if el, ok := p.items[id]; ok {
		p.size -= int64(len(el.Value.(*pieceItem).data))
		el.Value.(*pieceItem).data = data
		p.size += int64(len(data))
		p.lru.MoveToFront(el)
	} else {
		p.items[id] = p.lru.PushFront(&pieceItem{id: id, data: data})
		p.size += int64(len(data))
	}
	for p.size > p.max && p.lru.Len() > 0 {
		el := p.lru.Back()
		it := el.Value.(*pieceItem)
		p.lru.Remove(el)
		delete(p.items, it.id)
		p.size -= int64(len(it.data))
	}
}

func (p *pieceCache) drop(key string, ver, idx int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if el, ok := p.items[pieceID{key, ver, idx}]; ok {
		p.size -= int64(len(el.Value.(*pieceItem).data))
		p.lru.Remove(el)
		delete(p.items, pieceID{key, ver, idx})
	}
}

func (p *pieceCache) dropObject(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, el := range p.items {
		if id.key == key {
			p.size -= int64(len(el.Value.(*pieceItem).data))
			p.lru.Remove(el)
			delete(p.items, id)
		}
	}
}
