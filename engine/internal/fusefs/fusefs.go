// Package fusefs exposes a blockfs drive through WinFsp's FUSE layer
// (via cgofuse, which needs no C compiler on Windows).
package fusefs

import (
	"errors"
	"hash/fnv"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/BxiiDN/AllClouds/engine/internal/blockfs"
	"github.com/BxiiDN/AllClouds/engine/internal/cloudfiles"
	"github.com/winfsp/cgofuse/fuse"
)

// FS implements fuse.FileSystemInterface on top of blockfs.
type FS struct {
	fuse.FileSystemBase
	b        *blockfs.FS
	cf       *cloudfiles.FS // existing files of the accounts under \Cloud Files (may be nil)
	logf     func(string, ...any)
	initHook func()
}

// Init is called by WinFsp when the file system is ready.
func (f *FS) Init() {
	if f.initHook != nil {
		f.initHook()
	}
}

// SetCloudFiles enables the \Cloud Files folder.
func (f *FS) SetCloudFiles(cf *cloudfiles.FS) { f.cf = cf }

// cloud reports whether path belongs to \Cloud Files.
func (f *FS) cloud(path string) (string, bool) {
	if f.cf == nil {
		return "", false
	}
	return cloudfiles.Split(path)
}

// New creates the adapter.
func New(b *blockfs.FS, logf func(string, ...any)) *FS {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &FS{b: b, logf: logf}
}

// guard turns a panic inside a file system callback into EIO instead of
// crashing the engine (which would drop the drive and RAM buffers).
func (f *FS) guard(op string, rc *int) {
	if r := recover(); r != nil {
		f.logf("PANIC in %s: %v\n%s", op, r, debug.Stack())
		*rc = -fuse.EIO
	}
}

func errc(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, blockfs.ErrNoEnt):
		return -fuse.ENOENT
	case errors.Is(err, blockfs.ErrExist):
		return -fuse.EEXIST
	case errors.Is(err, blockfs.ErrNotDir):
		return -fuse.ENOTDIR
	case errors.Is(err, blockfs.ErrIsDir):
		return -fuse.EISDIR
	case errors.Is(err, blockfs.ErrNotEmpty):
		return -fuse.ENOTEMPTY
	case errors.Is(err, blockfs.ErrInval):
		return -fuse.EINVAL
	case errors.Is(err, blockfs.ErrNoSpace):
		return -fuse.ENOSPC
	case errors.Is(err, blockfs.ErrBadFH):
		return -fuse.EBADF
	case errors.Is(err, cloudfiles.ErrCrossDevice):
		return -fuse.EXDEV
	case errors.Is(err, cloudfiles.ErrReadOnly):
		return -fuse.EACCES
	default:
		return -fuse.EIO
	}
}

func ts(ns int64) fuse.Timespec { return fuse.NewTimespec(time.Unix(0, ns)) }

func fill(st *fuse.Stat_t, a blockfs.Attr) {
	*st = fuse.Stat_t{}
	st.Ino = a.Ino
	st.Mode = a.Mode
	st.Nlink = a.Nlink
	st.Size = a.Size
	st.Atim, st.Mtim, st.Ctim, st.Birthtim = ts(a.Atime), ts(a.Mtime), ts(a.Ctime), ts(a.Btime)
	st.Blksize = 4096
	st.Blocks = (a.Size + 511) / 512
	st.Flags = a.Flags
}

const noFH = ^uint64(0)

// Statfs reports the combined real capacity of the drive's accounts.
func (f *FS) Statfs(path string, st *fuse.Statfs_t) (rc int) {
	defer f.guard("Statfs", &rc)
	s := f.b.Statfs()
	const bs = 4096
	total, free := s.Total, s.Free
	if total <= 0 { // capacity not reported (yet): do not block installers
		total, free = 1<<40, 1<<40
	}
	*st = fuse.Statfs_t{Bsize: bs, Frsize: bs, Blocks: uint64(total) / bs, Bfree: uint64(free) / bs,
		Bavail: uint64(free) / bs, Files: s.Files, Ffree: 1 << 30, Favail: 1 << 30, Namemax: 255}
	return 0
}

// Getattr implements fuse.
func (f *FS) Getattr(path string, st *fuse.Stat_t, fh uint64) (rc int) {
	defer f.guard("Getattr", &rc)
	var a blockfs.Attr
	var err error
	if rel, ok := f.cloud(path); ok {
		if cloudfiles.IsHandle(fh) {
			a, err = f.cf.GetattrFH(fh)
		} else {
			a, err = f.cf.Getattr(rel)
		}
		if err != nil {
			return errc(err)
		}
		fill(st, a)
		return 0
	}
	if fh != noFH {
		a, err = f.b.GetattrFH(fh)
		if errors.Is(err, blockfs.ErrBadFH) {
			a, err = f.b.Getattr(path)
		}
	} else {
		a, err = f.b.Getattr(path)
	}
	if err != nil {
		return errc(err)
	}
	fill(st, a)
	return 0
}

// Getpath returns the stored case of a path.
func (f *FS) Getpath(path string, fh uint64) (rc int, s_ string) {
	defer f.guard("Getpath", &rc)
	if rel, ok := f.cloud(path); ok {
		p, err := f.cf.CanonicalPath(rel)
		if err != nil {
			return errc(err), ""
		}
		return 0, p
	}
	p, err := f.b.CanonicalPath(path)
	if err != nil {
		return errc(err), ""
	}
	return 0, p
}

// Mkdir implements fuse.
func (f *FS) Mkdir(path string, mode uint32) (rc int) {
	defer f.guard("Mkdir", &rc)
	if rel, ok := f.cloud(path); ok {
		return errc(f.cf.Mkdir(rel))
	}
	return errc(f.b.Mkdir(path, mode))
}

// Unlink implements fuse.
func (f *FS) Unlink(path string) (rc int) {
	defer f.guard("Unlink", &rc)
	if rel, ok := f.cloud(path); ok {
		return errc(f.cf.Remove(rel, false))
	}
	return errc(f.b.Unlink(path))
}

// Rmdir implements fuse.
func (f *FS) Rmdir(path string) (rc int) {
	defer f.guard("Rmdir", &rc)
	if rel, ok := f.cloud(path); ok {
		return errc(f.cf.Remove(rel, true))
	}
	return errc(f.b.Rmdir(path))
}

// Rename implements fuse.
func (f *FS) Rename(oldpath, newpath string) (rc int) {
	defer f.guard("Rename", &rc)
	a, inA := f.cloud(oldpath)
	b, inB := f.cloud(newpath)
	switch {
	case inA && inB:
		return errc(f.cf.Rename(a, b))
	case inA || inB:
		return -fuse.EXDEV // Windows copies and deletes instead
	}
	if f.cf != nil && strings.EqualFold(strings.Trim(newpath, "/\\"), cloudfiles.Folder) {
		return -fuse.EEXIST
	}
	return errc(f.b.Rename(oldpath, newpath))
}

// Symlink implements fuse.
func (f *FS) Symlink(target, newpath string) (rc int) {
	defer f.guard("Symlink", &rc)
	if _, ok := f.cloud(newpath); ok {
		return -fuse.EACCES
	}
	return errc(f.b.Symlink(target, newpath))
}

// Readlink implements fuse.
func (f *FS) Readlink(path string) (rc int, s_ string) {
	defer f.guard("Readlink", &rc)
	t, err := f.b.Readlink(path)
	return errc(err), t
}

// Chmod implements fuse.
func (f *FS) Chmod(path string, mode uint32) (rc int) {
	defer f.guard("Chmod", &rc)
	if _, ok := f.cloud(path); ok {
		return 0
	}
	return errc(f.b.Chmod(path, mode))
}

// Chown is accepted and ignored (ownership is mapped by WinFsp).
func (f *FS) Chown(path string, uid, gid uint32) int { return 0 }

// Utimens implements fuse.
func (f *FS) Utimens(path string, tmsp []fuse.Timespec) (rc int) {
	defer f.guard("Utimens", &rc)
	if _, ok := f.cloud(path); ok {
		return 0
	}
	at, mt := int64(-1), int64(-1)
	if len(tmsp) > 0 {
		at = tmsp[0].Time().UnixNano()
	}
	if len(tmsp) > 1 {
		mt = tmsp[1].Time().UnixNano()
	}
	return errc(f.b.Utimens(path, at, mt))
}

// Chflags stores Windows file attributes.
func (f *FS) Chflags(path string, flags uint32) (rc int) {
	defer f.guard("Chflags", &rc)
	if _, ok := f.cloud(path); ok {
		return 0
	}
	return errc(f.b.Chflags(path, flags))
}

// Setcrtime stores the creation time.
func (f *FS) Setcrtime(path string, t fuse.Timespec) (rc int) {
	defer f.guard("Setcrtime", &rc)
	if _, ok := f.cloud(path); ok {
		return 0
	}
	return errc(f.b.Setcrtime(path, t.Time().UnixNano()))
}

// Setchgtime is accepted (ctime is maintained internally).
func (f *FS) Setchgtime(path string, t fuse.Timespec) int { return 0 }

// Access always grants access; Windows ACLs are produced by WinFsp.
func (f *FS) Access(path string, mask uint32) int { return 0 }

// Create implements fuse.
func (f *FS) Create(path string, flags int, mode uint32) (rc int, fh_ uint64) {
	defer f.guard("Create", &rc)
	if rel, ok := f.cloud(path); ok {
		fh, err := f.cf.Create(rel)
		if err != nil {
			return errc(err), noFH
		}
		return 0, fh
	}
	fh, err := f.b.Create(path, mode, flags)
	if err != nil {
		return errc(err), noFH
	}
	return 0, fh
}

// Open implements fuse.
func (f *FS) Open(path string, flags int) (rc int, fh_ uint64) {
	defer f.guard("Open", &rc)
	if rel, ok := f.cloud(path); ok {
		acc := flags & fuse.O_ACCMODE
		fh, err := f.cf.Open(rel, acc == fuse.O_WRONLY || acc == fuse.O_RDWR, flags&fuse.O_TRUNC != 0)
		if err != nil {
			return errc(err), noFH
		}
		return 0, fh
	}
	fh, err := f.b.Open(path, flags, flags&fuse.O_TRUNC != 0)
	if err != nil {
		return errc(err), noFH
	}
	return 0, fh
}

// Truncate implements fuse.
func (f *FS) Truncate(path string, size int64, fh uint64) (rc int) {
	defer f.guard("Truncate", &rc)
	if rel, ok := f.cloud(path); ok {
		if cloudfiles.IsHandle(fh) {
			return errc(f.cf.Truncate(fh, size))
		}
		return errc(f.cf.TruncatePath(rel, size))
	}
	if fh != noFH {
		if err := f.b.TruncateFH(fh, size); !errors.Is(err, blockfs.ErrBadFH) {
			return errc(err)
		}
	}
	return errc(f.b.Truncate(path, size))
}

// Read implements fuse.
func (f *FS) Read(path string, buff []byte, ofst int64, fh uint64) (rc int) {
	defer f.guard("Read", &rc)
	var n int
	var err error
	if cloudfiles.IsHandle(fh) && f.cf != nil {
		n, err = f.cf.Read(fh, buff, ofst)
	} else {
		n, err = f.b.Read(fh, buff, ofst)
	}
	if err != nil {
		f.logf("read %s: %v", path, err)
		return errc(err)
	}
	return n
}

// Write implements fuse.
func (f *FS) Write(path string, buff []byte, ofst int64, fh uint64) (rc int) {
	defer f.guard("Write", &rc)
	var n int
	var err error
	if cloudfiles.IsHandle(fh) && f.cf != nil {
		n, err = f.cf.Write(fh, buff, ofst)
	} else {
		n, err = f.b.Write(fh, buff, ofst)
	}
	if err != nil {
		f.logf("write %s: %v", path, err)
		return errc(err)
	}
	return n
}

// Flush starts the upload of the file's data (close is not blocked).
func (f *FS) Flush(path string, fh uint64) (rc int) {
	defer f.guard("Flush", &rc)
	if cloudfiles.IsHandle(fh) {
		return 0 // committed on Release, after the cache manager finished writing
	}
	return errc(f.b.Flush(fh))
}

// Release implements fuse.
func (f *FS) Release(path string, fh uint64) (rc int) {
	defer f.guard("Release", &rc)
	if cloudfiles.IsHandle(fh) && f.cf != nil {
		return errc(f.cf.Release(fh))
	}
	return errc(f.b.Release(fh))
}

// Fsync waits until the file's data is stored in the cloud.
func (f *FS) Fsync(path string, datasync bool, fh uint64) (rc int) {
	defer f.guard("Fsync", &rc)
	if cloudfiles.IsHandle(fh) {
		return 0
	}
	return errc(f.b.Fsync(fh))
}

// Opendir implements fuse.
func (f *FS) Opendir(path string) (rc int, fh_ uint64) {
	defer f.guard("Opendir", &rc)
	var a blockfs.Attr
	var err error
	if rel, ok := f.cloud(path); ok {
		a, err = f.cf.Getattr(rel)
	} else {
		a, err = f.b.Getattr(path)
	}
	if err != nil {
		return errc(err), noFH
	}
	if a.Mode&blockfs.ModeTypeMask != blockfs.ModeDir {
		return -fuse.ENOTDIR, noFH
	}
	return 0, noFH
}

// Readdir lists a directory with attributes (readdir-plus).
func (f *FS) Readdir(path string, fill_ func(name string, stat *fuse.Stat_t, ofst int64) bool, ofst int64, fh uint64) (rc int) {
	defer f.guard("Readdir", &rc)
	var ents []blockfs.DirEntry
	var err error
	var self blockfs.Attr
	var selfErr error
	if rel, ok := f.cloud(path); ok {
		ents, err = f.cf.ReadDir(rel)
		self, selfErr = f.cf.Getattr(rel)
	} else {
		ents, err = f.b.ReadDir(path)
		self, selfErr = f.b.Getattr(path)
		if err == nil && f.cf != nil && strings.Trim(path, "/\\") == "" {
			if a, aerr := f.cf.Getattr(""); aerr == nil {
				ents = append(ents, blockfs.DirEntry{Name: cloudfiles.Folder, Attr: a})
			}
		}
	}
	if err != nil {
		return errc(err)
	}
	if a, err := self, selfErr; err == nil {
		var st fuse.Stat_t
		fill(&st, a)
		fill_(".", &st, 0)
		fill_("..", nil, 0)
	}
	for _, e := range ents {
		var st fuse.Stat_t
		fill(&st, e.Attr)
		if !fill_(e.Name, &st, 0) {
			break
		}
	}
	return 0
}

// Releasedir implements fuse.
func (f *FS) Releasedir(path string, fh uint64) int { return 0 }

// Mount is a mounted drive.
type Mount struct {
	host  *fuse.FileSystemHost
	point string
	done  chan struct{}
	once  sync.Once
}

// MountOptions returns the WinFsp options used for a Cloud SSD drive.
func MountOptions(label, driveID string) []string {
	h := fnv.New32a()
	h.Write([]byte(driveID))
	label = strings.Map(func(r rune) rune {
		if r == ',' || r == '=' || r < 32 {
			return '_'
		}
		return r
	}, label)
	return []string{
		"-o", "uid=-1", "-o", "gid=-1", "-o", "umask=0",
		"-o", "ExactFileSystemName=NTFS",
		"-o", "volname=" + label,
		"-o", "VolumeSerialNumber=" + itoa(h.Sum32()),
		"-o", "FileInfoTimeout=-1", // enables the Windows cache manager (RAM only)
		"-o", "DirInfoTimeout=1000",
		"-o", "VolumeInfoTimeout=5000",
		"-o", "KeepFileCache",
		"-o", "ThreadCount=16",
	}
}

func itoa(v uint32) string {
	if v == 0 {
		return "0"
	}
	var b [10]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// Start mounts fsys at mountpoint (e.g. "X:"). It returns once the mount
// is ready or failed.
func Start(fsys *FS, mountpoint string, opts []string) (*Mount, error) {
	host := fuse.NewFileSystemHost(fsys)
	host.SetCapCaseInsensitive(true)
	host.SetCapReaddirPlus(true)
	host.SetUseIno(true)
	m := &Mount{host: host, point: mountpoint, done: make(chan struct{})}
	ready := make(chan bool, 1)
	initDone := make(chan struct{})
	fsys.initHook = func() { close(initDone) }
	go func() {
		defer close(m.done)
		ok := host.Mount(mountpoint, opts)
		ready <- ok
	}()
	select {
	case <-initDone:
		return m, nil
	case ok := <-ready:
		if !ok {
			return nil, errors.New("WinFsp mount failed for " + mountpoint + " (is WinFsp installed and the drive letter free?)")
		}
		return m, nil
	case <-time.After(60 * time.Second):
		host.Unmount()
		return nil, errors.New("timed out mounting " + mountpoint)
	}
}

// Unmount detaches the drive.
func (m *Mount) Unmount() {
	m.once.Do(func() {
		m.host.Unmount()
		select {
		case <-m.done:
		case <-time.After(30 * time.Second):
		}
	})
}

// Done is closed when the mount ends.
func (m *Mount) Done() <-chan struct{} { return m.done }
