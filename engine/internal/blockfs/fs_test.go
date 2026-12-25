package blockfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func init() {
	backoffBase = time.Millisecond
}

type env struct {
	t      *testing.T
	dir    string
	stores []*memStore
	pool   *Pool
	fs     *FS
	layout Layout
}

func newEnv(t *testing.T, blockSize int64, nStores int) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), layout: Layout{DriveID: "testdrive", BlockSize: blockSize}}
	for i := 0; i < nStores; i++ {
		e.stores = append(e.stores, newMemStore(fmt.Sprintf("acct%d", i), 10<<30))
	}
	e.open()
	return e
}

func (e *env) open() {
	e.t.Helper()
	var ss []Store
	for _, s := range e.stores {
		ss = append(ss, s)
	}
	e.pool = NewPool(ss...)
	tun := PresetTuning(ModeBalanced)
	tun.WriteBackDelay = 20 * time.Millisecond
	fs, err := Open(Config{Layout: e.layout, Tuning: tun, MetaDir: filepath.Join(e.dir, "meta"), Pool: e.pool,
		Logf: func(f string, a ...any) { e.t.Logf(f, a...) }})
	if err != nil {
		e.t.Fatal(err)
	}
	e.fs = fs
}

func (e *env) close() {
	e.t.Helper()
	if err := e.fs.Close(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

// crash abandons the FS without flushing (simulates power loss).
func (e *env) crash() {
	e.fs.closed.Store(true)
	e.fs.cancel()
	e.fs.pk.stop()
	e.fs.dlSem.cond.Broadcast()
	e.fs.wg.Wait()
	e.fs.j.mu.Lock()
	if e.fs.j.f != nil {
		_ = e.fs.j.f.Close() // buffered, un-synced records are lost
		e.fs.j.f, e.fs.j.w = nil, nil
	}
	e.fs.j.mu.Unlock()
}

func (e *env) write(p string, data []byte) {
	e.t.Helper()
	fh, err := e.fs.Create(p, 0644, 0)
	if errors.Is(err, ErrExist) {
		fh, err = e.fs.Open(p, 0, true)
	}
	if err != nil {
		e.t.Fatalf("create %s: %v", p, err)
	}
	if n, err := e.fs.Write(fh, data, 0); err != nil || n != len(data) {
		e.t.Fatalf("write %s: %d %v", p, n, err)
	}
	if err := e.fs.Release(fh); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) read(p string) []byte {
	e.t.Helper()
	a, err := e.fs.Getattr(p)
	if err != nil {
		e.t.Fatalf("getattr %s: %v", p, err)
	}
	fh, err := e.fs.Open(p, 0, false)
	if err != nil {
		e.t.Fatal(err)
	}
	defer e.fs.Release(fh)
	buf := make([]byte, a.Size)
	// read in odd sized chunks to exercise piece boundaries
	for off := 0; off < len(buf); {
		n := min(len(buf)-off, 77777)
		got, err := e.fs.Read(fh, buf[off:off+n], int64(off))
		if err != nil || got != n {
			e.t.Fatalf("read %s at %d: %d %v", p, off, got, err)
		}
		off += n
	}
	return buf
}

func rnd(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func (e *env) dropCache() { e.fs.cache.setMax(0); e.fs.cache.setMax(64 << 20) }

func TestWriteReadReopen(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	if err := e.fs.Mkdir("/Games", 0755); err != nil {
		t.Fatal(err)
	}
	data := rnd(1, 5<<20+12345)
	e.write("/Games/big.bin", data)
	e.write("/Games/small.txt", []byte("hello cloud"))
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.dropCache()
	if !bytes.Equal(e.read("/Games/big.bin"), data) {
		t.Fatal("big file mismatch after upload")
	}
	e.close()
	e.open()
	defer e.close()
	if !bytes.Equal(e.read("/Games/big.bin"), data) {
		t.Fatal("big file mismatch after reopen")
	}
	if got := string(e.read("/games/SMALL.TXT")); got != "hello cloud" {
		t.Fatalf("case-insensitive lookup returned %q", got)
	}
}

func TestRandomIOAgainstModel(t *testing.T) {
	e := newEnv(t, 512<<10, 2)
	defer e.close()
	model := []byte{}
	fh, err := e.fs.Create("/r.dat", 0644, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(42))
	for i := 0; i < 400; i++ {
		switch r.Intn(10) {
		case 0: // truncate
			ns := int64(r.Intn(6 << 20))
			if err := e.fs.TruncateFH(fh, ns); err != nil {
				t.Fatal(err)
			}
			if ns < int64(len(model)) {
				model = model[:ns]
			} else {
				model = append(model, make([]byte, ns-int64(len(model)))...)
			}
		case 1: // fsync + drop cache
			if err := e.fs.Fsync(fh); err != nil {
				t.Fatal(err)
			}
			e.dropCache()
		case 2, 3, 4, 5: // write
			off := int64(r.Intn(6 << 20))
			n := 1 + r.Intn(700<<10)
			buf := make([]byte, n)
			r.Read(buf)
			if r.Intn(4) == 0 {
				clear(buf) // zero runs exercise sparse blocks
			}
			if _, err := e.fs.Write(fh, buf, off); err != nil {
				t.Fatal(err)
			}
			if end := off + int64(n); end > int64(len(model)) {
				model = append(model, make([]byte, end-int64(len(model)))...)
			}
			copy(model[off:], buf)
		default: // read
			if len(model) == 0 {
				continue
			}
			off := int64(r.Intn(len(model)))
			n := 1 + r.Intn(900<<10)
			buf := make([]byte, n)
			got, err := e.fs.Read(fh, buf, off)
			if err != nil {
				t.Fatal(err)
			}
			want := model[off:min(off+int64(n), int64(len(model)))]
			if !bytes.Equal(buf[:got], want) {
				t.Fatalf("step %d: read mismatch at %d len %d", i, off, n)
			}
		}
	}
	if err := e.fs.Fsync(fh); err != nil {
		t.Fatal(err)
	}
	e.fs.Release(fh)
	e.dropCache()
	if !bytes.Equal(e.read("/r.dat"), model) {
		t.Fatal("final content mismatch")
	}
}

func TestDedupAndZeroBlocks(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	data := rnd(7, 8<<20)
	e.write("/a.pak", data)
	e.write("/b.pak", data)                      // identical content
	e.write("/sparse.img", make([]byte, 16<<20)) // all zeros
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	up := e.stores[0].putBytes.Load()
	// 8 MiB of unique data plus metadata; never 16 MiB or more
	if up > 9<<20 {
		t.Fatalf("uploaded %d bytes, dedup/zero handling failed", up)
	}
	st := e.fs.Stats()
	if st.DedupBlocks < 8 || st.ZeroBlocks < 16 {
		t.Fatalf("stats %+v", st)
	}
	e.dropCache()
	if !bytes.Equal(e.read("/b.pak"), data) || !bytes.Equal(e.read("/sparse.img"), make([]byte, 16<<20)) {
		t.Fatal("content mismatch")
	}
}

func TestSmallFilesArePacked(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	e.fs.Mkdir("/shaders", 0755)
	for i := 0; i < 300; i++ {
		e.write(fmt.Sprintf("/shaders/s%03d.bin", i), rnd(int64(i), 1000+i*10))
	}
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	objs := e.stores[0].count("/o/")
	if objs > 20 {
		t.Fatalf("300 small files produced %d objects, packing failed", objs)
	}
	e.dropCache()
	for i := 0; i < 300; i += 37 {
		if !bytes.Equal(e.read(fmt.Sprintf("/shaders/s%03d.bin", i)), rnd(int64(i), 1000+i*10)) {
			t.Fatalf("file %d mismatch", i)
		}
	}
}

func TestCrashRecovery(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	synced := rnd(3, 3<<20)
	e.write("/save.dat", synced)
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	// unsynced overwrite then crash: either old or new content per block is
	// acceptable, but every reference must point at an existing object.
	fh, _ := e.fs.Open("/save.dat", 0, false)
	e.fs.Write(fh, rnd(4, 1<<20), 512<<10)
	e.crash()
	e.open()
	defer e.close()
	got := e.read("/save.dat")
	if len(got) != len(synced) {
		t.Fatalf("size %d", len(got))
	}
	if !bytes.Equal(got[:512<<10], synced[:512<<10]) || !bytes.Equal(got[2<<20:], synced[2<<20:]) {
		t.Fatal("untouched region changed")
	}
	e.fs.mu.RLock()
	for _, n := range e.fs.st.Nodes {
		for _, r := range n.Blocks {
			if !r.IsHole() && e.fs.st.Objects[r.Obj] == nil {
				t.Fatalf("dangling block reference to object %d", r.Obj)
			}
		}
	}
	e.fs.mu.RUnlock()
}

func TestRecoverMetadataFromCloud(t *testing.T) {
	e := newEnv(t, 1<<20, 2)
	data := rnd(9, 2<<20)
	e.fs.Mkdir("/x", 0755)
	e.write("/x/file", data)
	e.close() // Close uploads a cloud snapshot
	if err := os.RemoveAll(filepath.Join(e.dir, "meta")); err != nil {
		t.Fatal(err)
	}
	e.open()
	defer e.close()
	if !bytes.Equal(e.read("/x/file"), data) {
		t.Fatal("recovered content mismatch")
	}
}

func TestChecksumDetectsCorruption(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	e.write("/c.bin", rnd(5, 4<<20))
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.stores[0].corruptFirstObject("/o/") == "" {
		t.Fatal("nothing to corrupt")
	}
	e.dropCache()
	fh, _ := e.fs.Open("/c.bin", 0, false)
	defer e.fs.Release(fh)
	buf := make([]byte, 4<<20)
	if _, err := e.fs.Read(fh, buf, 0); !errors.Is(err, ErrIO) {
		t.Fatalf("expected ErrIO for corrupted data, got %v", err)
	}
	if e.fs.Stats().ChecksumErrors == 0 {
		t.Fatal("checksum error not counted")
	}
}

func TestNamespace(t *testing.T) {
	e := newEnv(t, 256<<10, 1)
	defer e.close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.fs.Mkdir("/a", 0755))
	must(e.fs.Mkdir("/a/b", 0755))
	e.write("/a/b/f.txt", []byte("one"))
	if err := e.fs.Mkdir("/A", 0755); !errors.Is(err, ErrExist) {
		t.Fatalf("case-insensitive mkdir: %v", err)
	}
	if err := e.fs.Rmdir("/a"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("rmdir non-empty: %v", err)
	}
	if err := e.fs.Rename("/a", "/a/b/c"); !errors.Is(err, ErrInval) {
		t.Fatalf("rename into itself: %v", err)
	}
	must(e.fs.Rename("/a/b/f.txt", "/a/g.txt"))
	e.write("/a/h.txt", []byte("two"))
	must(e.fs.Rename("/a/h.txt", "/a/g.txt")) // replace
	if got := string(e.read("/a/g.txt")); got != "two" {
		t.Fatalf("got %q", got)
	}
	must(e.fs.Rename("/a/g.txt", "/a/G.TXT")) // case-only rename
	ents, _ := e.fs.ReadDir("/a")
	names := []string{}
	for _, d := range ents {
		names = append(names, d.Name)
	}
	if fmt.Sprint(names) != "[G.TXT b]" {
		t.Fatalf("entries %v", names)
	}
	must(e.fs.Unlink("/a/G.TXT"))
	must(e.fs.Rmdir("/a/b"))
	must(e.fs.Rmdir("/a"))
	if _, err := e.fs.Getattr("/a"); !errors.Is(err, ErrNoEnt) {
		t.Fatalf("getattr removed dir: %v", err)
	}
	must(e.fs.Symlink("target/path", "/lnk"))
	if tg, _ := e.fs.Readlink("/lnk"); tg != "target/path" {
		t.Fatalf("readlink %q", tg)
	}
}

func TestTruncateShrinkThenGrowReadsZeros(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	e.write("/t", rnd(11, 3<<20))
	e.fs.Sync(context.Background())
	if err := e.fs.Truncate("/t", 1<<20+100); err != nil {
		t.Fatal(err)
	}
	if err := e.fs.Truncate("/t", 3<<20); err != nil {
		t.Fatal(err)
	}
	e.dropCache()
	got := e.read("/t")
	want := append(rnd(11, 3<<20)[:1<<20+100], make([]byte, 3<<20-(1<<20+100))...)
	if !bytes.Equal(got, want) {
		t.Fatal("bytes after shrink+grow are not zero")
	}
}

func TestGarbageCollection(t *testing.T) {
	old := gcDelay
	gcDelay = 0
	defer func() { gcDelay = old }()
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	e.write("/g", rnd(1, 4<<20))
	e.fs.Sync(context.Background())
	before := e.stores[0].count("/o/")
	e.write("/g", rnd(2, 4<<20)) // overwrite: old objects become garbage
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	e.fs.gc(context.Background())
	after := e.stores[0].count("/o/")
	if after > before {
		t.Fatalf("objects before %d after %d: old data not collected", before, after)
	}
	e.dropCache()
	if !bytes.Equal(e.read("/g"), rnd(2, 4<<20)) {
		t.Fatal("content wrong after gc")
	}
}

func TestFailoverToSecondAccount(t *testing.T) {
	e := newEnv(t, 1<<20, 2)
	defer e.close()
	e.stores[0].failPuts.Store(true)
	data := rnd(8, 3<<20)
	e.write("/f", data)
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.stores[1].count("/o/") == 0 {
		t.Fatal("no object stored on the healthy account")
	}
	e.dropCache()
	if !bytes.Equal(e.read("/f"), data) {
		t.Fatal("mismatch")
	}
}

func TestConcurrentFiles(t *testing.T) {
	e := newEnv(t, 512<<10, 3)
	defer e.close()
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			p := fmt.Sprintf("/w%d", w)
			data := rnd(int64(100+w), 2<<20+w*1000)
			fh, err := e.fs.Create(p, 0644, 0)
			if err != nil {
				t.Error(err)
				return
			}
			for off := 0; off < len(data); off += 65536 {
				end := min(off+65536, len(data))
				if _, err := e.fs.Write(fh, data[off:end], int64(off)); err != nil {
					t.Error(err)
					return
				}
			}
			if err := e.fs.Fsync(fh); err != nil {
				t.Error(err)
			}
			buf := make([]byte, len(data))
			if _, err := e.fs.Read(fh, buf, 0); err != nil || !bytes.Equal(buf, data) {
				t.Errorf("worker %d mismatch %v", w, err)
			}
			e.fs.Release(fh)
		}(w)
	}
	wg.Wait()
}

func TestDirtyMemoryIsBounded(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	tun := e.fs.Tuning()
	tun.DirtyBytes = 16 << 20
	e.fs.SetTuning(tun)
	e.stores[0].latency = 5 * time.Millisecond
	fh, _ := e.fs.Create("/stream", 0644, 0)
	var peak int64
	chunk := rnd(1, 1<<20)
	for i := 0; i < 64; i++ {
		c := append([]byte(nil), chunk...)
		c[0] = byte(i)
		if _, err := e.fs.Write(fh, c, int64(i)<<20); err != nil {
			t.Fatal(err)
		}
		peak = max(peak, e.fs.DirtyBytes())
	}
	if peak > 17<<20 {
		t.Fatalf("dirty RAM peaked at %d bytes, limit 16 MiB", peak)
	}
	if err := e.fs.Fsync(fh); err != nil {
		t.Fatal(err)
	}
	e.fs.Release(fh)
}

func TestNoFileDataOnLocalDisk(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	data := rnd(77, 32<<20)
	marker := sha256.Sum256(data[:4096])
	e.write("/game.pak", data)
	e.close()
	var total int64
	filepath.Walk(e.dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
			b, _ := os.ReadFile(p)
			if bytes.Contains(b, data[:4096]) {
				t.Errorf("file data found on local disk in %s", p)
			}
		}
		return nil
	})
	_ = marker
	if total > 256<<10 {
		t.Fatalf("local metadata is %d bytes for a 32 MiB file", total)
	}
	e.open()
	defer e.close()
	if !bytes.Equal(e.read("/game.pak"), data) {
		t.Fatal("mismatch")
	}
}

func TestPredictiveTrace(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	e.fs.Mkdir("/Games", 0755)
	e.fs.Mkdir("/Games/Foo", 0755)
	data := rnd(12, 6<<20)
	e.write("/Games/Foo/data.pak", data)
	e.fs.Sync(context.Background())
	e.dropCache()
	// simulate a game loading a few scattered regions
	fh, _ := e.fs.Open("/Games/Foo/data.pak", 0, false)
	buf := make([]byte, 4096)
	for _, off := range []int64{5 << 20, 1 << 20, 3<<20 + 7} {
		e.fs.Read(fh, buf, off)
	}
	e.fs.Release(fh)
	e.fs.tr.persist(true)
	if e.fs.TraceInfo()["/GAMES/FOO"] < 3 {
		t.Fatalf("trace not recorded: %v", e.fs.TraceInfo())
	}
	e.dropCache()
	n, err := e.fs.Prefetch("/Games/Foo")
	if err != nil || n < 3*PieceSize {
		t.Fatalf("prefetch %d %v", n, err)
	}
	gets := e.stores[0].gets.Load()
	fh, _ = e.fs.Open("/Games/Foo/data.pak", 0, false)
	e.fs.Read(fh, buf, 1<<20)
	e.fs.Release(fh)
	if e.stores[0].gets.Load() != gets {
		t.Fatal("prefetched region was downloaded again")
	}
}

func TestSmallFilesUseLittleRAM(t *testing.T) {
	e := newEnv(t, 4<<20, 1)
	defer e.close()
	tun := e.fs.Tuning()
	tun.WriteBackDelay = time.Hour // keep everything dirty
	e.fs.SetTuning(tun)
	for i := 0; i < 200; i++ {
		fh, err := e.fs.Create(fmt.Sprintf("/f%d", i), 0644, 0)
		if err != nil {
			t.Fatal(err)
		}
		e.fs.Write(fh, rnd(int64(i), 1000), 0)
		e.fs.Release(fh)
	}
	if d := e.fs.DirtyBytes(); d > 200*growStep {
		t.Fatalf("200 small files hold %d bytes of dirty RAM", d)
	}
	// growing a small file to a full block keeps content intact
	fh, _ := e.fs.Open("/f7", 0, false)
	big := rnd(99, 3<<20)
	e.fs.Write(fh, big, 1000)
	e.fs.Fsync(fh)
	buf := make([]byte, 1000+len(big))
	e.fs.Read(fh, buf, 0)
	e.fs.Release(fh)
	if !bytes.Equal(buf[:1000], rnd(7, 1000)) || !bytes.Equal(buf[1000:], big) {
		t.Fatal("content wrong after buffer growth")
	}
}

// Many threads creating, opening, reading, renaming and closing small files
// at once (what robocopy /MT or a game launcher does).
func TestConcurrentNamespaceStress(t *testing.T) {
	e := newEnv(t, 1<<20, 2)
	defer e.close()
	e.fs.Mkdir("/d", 0755)
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				p := fmt.Sprintf("/d/w%d_%d.bin", w, i)
				data := rnd(int64(w*1000+i), 100+i*37)
				fh, err := e.fs.Create(p, 0644, 0)
				if err != nil {
					t.Error(err)
					return
				}
				e.fs.Write(fh, data, 0)
				e.fs.Flush(fh)
				e.fs.Release(fh)
				fh, err = e.fs.Open(p, 0, false)
				if err != nil {
					t.Error(err)
					return
				}
				buf := make([]byte, len(data))
				if _, err := e.fs.Read(fh, buf, 0); err != nil || !bytes.Equal(buf, data) {
					t.Errorf("%s mismatch %v", p, err)
				}
				e.fs.Getattr(p)
				e.fs.Release(fh)
				if i%10 == 0 {
					e.fs.ReadDir("/d")
					e.fs.Utimens(p, -1, time.Now().UnixNano())
					e.fs.Chflags(p, 0x20)
				}
				if i%7 == 0 {
					if err := e.fs.Rename(p, p+".x"); err != nil {
						t.Error(err)
					}
				}
			}
		}(w)
	}
	wg.Wait()
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// While the connection is down reads and uploads wait; when it comes back
// they complete without the application seeing an error.
func TestOutageWaitsInsteadOfFailing(t *testing.T) {
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	data := rnd(21, 3<<20)
	e.write("/g.pak", data)
	if err := e.fs.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.dropCache()
	e.stores[0].failGets.Store(true)
	e.stores[0].failPuts.Store(true)
	go func() {
		time.Sleep(1500 * time.Millisecond) // longer than the old retry budget
		e.stores[0].failGets.Store(false)
		e.stores[0].failPuts.Store(false)
	}()
	if got := e.read("/g.pak"); !bytes.Equal(got, data) {
		t.Fatal("content wrong after outage")
	}
	fh, _ := e.fs.Create("/new.bin", 0644, 0)
	e.fs.Write(fh, rnd(22, 2<<20), 0)
	e.stores[0].failPuts.Store(true)
	go func() { time.Sleep(1500 * time.Millisecond); e.stores[0].failPuts.Store(false) }()
	if err := e.fs.Fsync(fh); err != nil {
		t.Fatalf("fsync failed during outage instead of waiting: %v", err)
	}
	e.fs.Release(fh)
}

// A provider that keeps refusing uploads (HTTP 403) must not hang writers
// forever: once the RAM buffer is full they get an error, Fsync too. The
// buffered data is kept and uploaded as soon as the account accepts again.
func TestRejectedUploadsFailInsteadOfHanging(t *testing.T) {
	old := rejectGrace
	rejectGrace = 300 * time.Millisecond
	defer func() { rejectGrace = old }()
	e := newEnv(t, 1<<20, 1)
	defer e.close()
	tun := e.fs.Tuning()
	tun.DirtyBytes = 16 << 20
	e.fs.SetTuning(tun)
	e.stores[0].rejectPuts.Store(true)
	fh, err := e.fs.Create("/download.bin", 0644, 0)
	if err != nil {
		t.Fatal(err)
	}
	data := rnd(31, 48<<20)
	done := make(chan error, 1)
	var written int64
	go func() {
		for off := int64(0); off < int64(len(data)); off += 1 << 20 {
			if _, err := e.fs.Write(fh, data[off:off+1<<20], off); err != nil {
				done <- err
				return
			}
			written = off + 1<<20
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUploadsRejected) {
			t.Fatalf("write error = %v, want ErrUploadsRejected", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("write still blocked while the account refuses uploads")
	}
	if e.fs.Stats().UploadProblem == "" {
		t.Fatal("upload problem not reported in stats")
	}
	if err := e.fs.Fsync(fh); !errors.Is(err, ErrUploadsRejected) {
		t.Fatalf("fsync error = %v, want ErrUploadsRejected", err)
	}
	// the account accepts again: buffered data is uploaded, nothing lost
	e.stores[0].rejectPuts.Store(false)
	if err := e.fs.Fsync(fh); err != nil {
		t.Fatalf("fsync after recovery: %v", err)
	}
	e.fs.Release(fh)
	if e.fs.Stats().UploadProblem != "" {
		t.Fatal("upload problem still reported after a successful upload")
	}
	if got := e.read("/download.bin"); !bytes.Equal(got, data[:written]) {
		t.Fatalf("content after recovery differs (%d bytes written)", written)
	}
}
