package cloudfiles

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/BxiiDN/AllClouds/engine/internal/blockfs"
	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
)

func rnd(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

type tenv struct {
	t     *testing.T
	dirs  []string
	cf    *FS
	roots []fs.Fs
}

func newTEnv(t *testing.T) *tenv {
	e := &tenv{t: t}
	ctx := context.Background()
	var accts []Account
	for i, name := range []string{"TeraBox", "Google Drive"} {
		d := t.TempDir()
		f, err := fs.NewFs(ctx, filepath.ToSlash(d))
		if err != nil {
			t.Fatal(err)
		}
		e.dirs, e.roots = append(e.dirs, d), append(e.roots, f)
		ff := f
		accts = append(accts, Account{Name: name, Root: func() fs.Fs { return ff }})
		_ = i
	}
	e.cf = New(ctx, accts, t.Logf)
	return e
}

func (e *tenv) put(acct int, rel string, data []byte) {
	p := filepath.Join(e.dirs[acct], filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tenv) disk(acct int, rel string) []byte {
	b, err := os.ReadFile(filepath.Join(e.dirs[acct], filepath.FromSlash(rel)))
	if err != nil {
		e.t.Fatalf("%s: %v", rel, err)
	}
	return b
}

func (e *tenv) readAll(rel string) []byte {
	a, err := e.cf.Getattr(rel)
	if err != nil {
		e.t.Fatalf("getattr %s: %v", rel, err)
	}
	fh, err := e.cf.Open(rel, false, false)
	if err != nil {
		e.t.Fatal(err)
	}
	defer e.cf.Release(fh)
	out := make([]byte, a.Size)
	for off := 0; off < len(out); {
		n := min(len(out)-off, 300_000)
		got, err := e.cf.Read(fh, out[off:off+n], int64(off))
		if err != nil || got != n {
			e.t.Fatalf("read %s at %d: %d %v", rel, off, got, err)
		}
		off += n
	}
	return out
}

func names(ents []blockfs.DirEntry) map[string]bool {
	m := map[string]bool{}
	for _, d := range ents {
		m[d.Name] = true
	}
	return m
}

func TestExistingFilesAreShown(t *testing.T) {
	e := newTEnv(t)
	movie := rnd(1, 5<<20+123)
	e.put(0, "Videos/Holiday.mp4", movie)
	e.put(0, "notes.txt", []byte("hello"))
	e.put(0, "AllCloud/allcloud/x/o/aa/blob", []byte("internal"))
	root, err := e.cf.ReadDir("")
	if err != nil || !names(root)["TeraBox"] || !names(root)["Google Drive"] {
		t.Fatalf("accounts %v %v", names(root), err)
	}
	ents, err := e.cf.ReadDir("/TeraBox")
	if err != nil {
		t.Fatal(err)
	}
	n := names(ents)
	if !n["Videos"] || !n["notes.txt"] || n["AllCloud"] {
		t.Fatalf("entries %v (AllCloud storage must be hidden)", n)
	}
	if got := e.readAll("/terabox/VIDEOS/holiday.MP4"); !bytes.Equal(got, movie) {
		t.Fatal("content mismatch (case-insensitive path)")
	}
	if p, _ := e.cf.CanonicalPath("/terabox/videos/holiday.mp4"); p != "/Cloud Files/TeraBox/Videos/Holiday.mp4" {
		t.Fatalf("canonical %q", p)
	}
	if _, err := e.cf.Getattr("/TeraBox/AllCloud"); !errors.Is(err, blockfs.ErrNoEnt) {
		t.Fatalf("AllCloud folder visible: %v", err)
	}
}

func TestCopyNewFileOutOfOrder(t *testing.T) {
	e := newTEnv(t)
	data := rnd(2, 9<<20+777)
	fh, err := e.cf.Create("/TeraBox/Games/new.pak")
	if !errors.Is(err, blockfs.ErrNoEnt) {
		t.Fatalf("create in missing folder: %v", err)
	}
	if err := e.cf.Mkdir("/TeraBox/Games"); err != nil {
		t.Fatal(err)
	}
	fh, err = e.cf.Create("/TeraBox/Games/new.pak")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cf.Truncate(fh, int64(len(data))); err != nil { // Explorer preallocates
		t.Fatal(err)
	}
	// parallel writers delivering 256 KiB chunks in shuffled order
	const chunk = 256 << 10
	var offs []int
	for o := 0; o < len(data); o += chunk {
		offs = append(offs, o)
	}
	rand.New(rand.NewSource(3)).Shuffle(len(offs), func(i, j int) { offs[i], offs[j] = offs[j], offs[i] })
	var wg sync.WaitGroup
	work := make(chan int)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o := range work {
				end := min(o+chunk, len(data))
				if _, err := e.cf.Write(fh, data[o:end], int64(o)); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	for _, o := range offs {
		work <- o
	}
	close(work)
	wg.Wait()
	if a, _ := e.cf.GetattrFH(fh); a.Size != int64(len(data)) {
		t.Fatalf("size while writing %d", a.Size)
	}
	if err := e.cf.Release(fh); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(e.disk(0, "Games/new.pak"), data) {
		t.Fatal("uploaded content differs")
	}
	if !bytes.Equal(e.readAll("/TeraBox/Games/new.pak"), data) {
		t.Fatal("read back differs")
	}
}

func TestModifyRenameDelete(t *testing.T) {
	e := newTEnv(t)
	orig := rnd(4, 3<<20)
	e.put(1, "Docs/report.bin", orig)
	fh, err := e.cf.Open("/Google Drive/Docs/report.bin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	patch := []byte("PATCHED")
	if _, err := e.cf.Write(fh, patch, 1000); err != nil {
		t.Fatal(err)
	}
	if err := e.cf.Release(fh); err != nil {
		t.Fatal(err)
	}
	want := append([]byte(nil), orig...)
	copy(want[1000:], patch)
	if !bytes.Equal(e.disk(1, "Docs/report.bin"), want) {
		t.Fatal("in-place change not uploaded")
	}
	// opening for write without changing anything must not touch the file
	fh, _ = e.cf.Open("/Google Drive/Docs/report.bin", true, false)
	if err := e.cf.Release(fh); err != nil {
		t.Fatal(err)
	}
	if err := e.cf.Rename("/Google Drive/Docs/report.bin", "/Google Drive/Docs/final.bin"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(e.disk(1, "Docs/final.bin"), want) {
		t.Fatal("rename lost data")
	}
	if err := e.cf.Rename("/Google Drive/Docs/final.bin", "/TeraBox/final.bin"); !errors.Is(err, ErrCrossDevice) {
		t.Fatalf("cross-account move: %v", err)
	}
	if err := e.cf.Remove("/Google Drive/Docs", true); !errors.Is(err, blockfs.ErrNotEmpty) {
		t.Fatalf("rmdir non-empty: %v", err)
	}
	if err := e.cf.Remove("/Google Drive/Docs/final.bin", false); err != nil {
		t.Fatal(err)
	}
	if err := e.cf.Remove("/Google Drive/Docs", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.dirs[1], "Docs")); !os.IsNotExist(err) {
		t.Fatal("folder still exists")
	}
}

func TestSplit(t *testing.T) {
	for p, want := range map[string]bool{"/Cloud Files": true, "/cloud files/TeraBox/x": true, "/Cloud FilesX": false, "/Games": false, "/": false} {
		if _, ok := Split(p); ok != want {
			t.Errorf("Split(%q) = %v", p, ok)
		}
	}
}
