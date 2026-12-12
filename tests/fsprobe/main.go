// fsprobe exercises a mounted AllCloud drive the way Windows applications
// and game launchers do and prints a JSON report. Every check performs real
// I/O against the drive; nothing is simulated.
//
//	fsprobe write  X:\probe     create the test data set, save hashes
//	fsprobe verify X:\probe     re-read everything (e.g. after remount)
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"
)

type result struct {
	Name    string  `json:"name"`
	OK      bool    `json:"ok"`
	Detail  string  `json:"detail,omitempty"`
	Seconds float64 `json:"seconds"`
}

var results []result

func check(name string, fn func() (string, error)) {
	start := time.Now()
	detail, err := fn()
	r := result{Name: name, OK: err == nil, Detail: detail, Seconds: time.Since(start).Seconds()}
	if err != nil {
		r.Detail = err.Error()
	}
	results = append(results, r)
	status := "PASS"
	if !r.OK {
		status = "FAIL"
	}
	fmt.Fprintf(os.Stderr, "[%s] %-28s %6.2fs  %s\n", status, name, r.Seconds, r.Detail)
}

func data(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func fileSum(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func mbps(n int64, d time.Duration) string {
	return fmt.Sprintf("%.1f MB/s", float64(n)/1e6/d.Seconds())
}

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "child" {
		fmt.Println("child-ok")
		return
	}
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: fsprobe write|verify DIR")
		os.Exit(2)
	}
	mode, dir := os.Args[1], os.Args[2]
	hashFile := filepath.Join(dir, "hashes.json")
	switch mode {
	case "write":
		writeAll(dir, hashFile)
	case "verify":
		verifyAll(dir, hashFile)
	}
	out, _ := json.MarshalIndent(results, "", "  ")
	fmt.Println(string(out))
	for _, r := range results {
		if !r.OK {
			os.Exit(1)
		}
	}
}

func writeAll(dir, hashFile string) {
	hashes := map[string]string{}
	check("mkdir tree", func() (string, error) {
		return "", os.MkdirAll(filepath.Join(dir, "Game", "Data", "Textures"), 0o755)
	})
	check("sequential write 256 MiB", func() (string, error) {
		p := filepath.Join(dir, "Game", "Data", "big.pak")
		f, err := os.Create(p)
		if err != nil {
			return "", err
		}
		h := sha256.New()
		start := time.Now()
		var n int64
		for i := 0; i < 256; i++ {
			c := data(int64(i), 1<<20)
			h.Write(c)
			if _, err := f.Write(c); err != nil {
				f.Close()
				return "", err
			}
			n += int64(len(c))
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
		hashes["Game/Data/big.pak"] = hex.EncodeToString(h.Sum(nil))
		return mbps(n, time.Since(start)) + " (includes upload, fsync)", nil
	})
	check("sequential read 256 MiB", func() (string, error) {
		start := time.Now()
		s, err := fileSum(filepath.Join(dir, "Game", "Data", "big.pak"))
		if err != nil {
			return "", err
		}
		if s != hashes["Game/Data/big.pak"] {
			return "", fmt.Errorf("hash mismatch")
		}
		return mbps(256<<20, time.Since(start)), nil
	})
	check("random write+read (preallocated)", func() (string, error) {
		// launchers preallocate the file and then write chunks out of order
		p := filepath.Join(dir, "Game", "Data", "patched.bin")
		const size = 64 << 20
		model := make([]byte, size)
		f, err := os.Create(p)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if err := f.Truncate(size); err != nil {
			return "", err
		}
		r := rand.New(rand.NewSource(99))
		start := time.Now()
		for i := 0; i < 600; i++ {
			off := r.Int63n(size - 70000)
			n := 1 + r.Intn(65536)
			b := make([]byte, n)
			r.Read(b)
			if _, err := f.WriteAt(b, off); err != nil {
				return "", err
			}
			copy(model[off:], b)
			if i%5 == 0 {
				ro := r.Int63n(size - 70000)
				got := make([]byte, 4096)
				if _, err := f.ReadAt(got, ro); err != nil {
					return "", err
				}
				if !bytes.Equal(got, model[ro:ro+4096]) {
					return "", fmt.Errorf("random read mismatch at %d", ro)
				}
			}
		}
		if err := f.Sync(); err != nil {
			return "", err
		}
		hashes["Game/Data/patched.bin"] = sum(model)
		return fmt.Sprintf("600 writes in %.2fs", time.Since(start).Seconds()), nil
	})
	check("many small files", func() (string, error) {
		start := time.Now()
		for i := 0; i < 2000; i++ {
			rel := fmt.Sprintf("Game/Data/Textures/t%04d.dds", i)
			b := data(int64(1000+i), 512+(i*37)%30000)
			if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), b, 0o644); err != nil {
				return "", err
			}
			hashes[rel] = sum(b)
		}
		return fmt.Sprintf("2000 files in %.2fs", time.Since(start).Seconds()), nil
	})
	check("concurrent readers", func() (string, error) {
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for w := 0; w < 16; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := w; i < 2000; i += 16 {
					rel := fmt.Sprintf("Game/Data/Textures/t%04d.dds", i)
					b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
					if err != nil || sum(b) != hashes[rel] {
						errs <- fmt.Errorf("%s: %v", rel, err)
						return
					}
				}
			}(w)
		}
		wg.Wait()
		close(errs)
		return "", <-errs
	})
	check("rename / move / copy / delete", func() (string, error) {
		a := filepath.Join(dir, "Game", "a.txt")
		if err := os.WriteFile(a, []byte("alpha"), 0o644); err != nil {
			return "", err
		}
		b := filepath.Join(dir, "Game", "Data", "b.txt")
		if err := os.Rename(a, b); err != nil {
			return "", err
		}
		if _, err := os.Stat(a); !os.IsNotExist(err) {
			return "", fmt.Errorf("source still exists after move")
		}
		c := filepath.Join(dir, "Game", "c.txt")
		src, _ := os.ReadFile(b)
		if err := os.WriteFile(c, src, 0o644); err != nil {
			return "", err
		}
		if err := os.Rename(filepath.Join(dir, "Game", "Data", "Textures"), filepath.Join(dir, "Game", "Data", "Tex")); err != nil {
			return "", err
		}
		if err := os.Rename(filepath.Join(dir, "Game", "Data", "Tex"), filepath.Join(dir, "Game", "Data", "Textures")); err != nil {
			return "", err
		}
		if err := os.Remove(c); err != nil {
			return "", err
		}
		// case-insensitive lookup, case-preserving names
		got, err := os.ReadFile(filepath.Join(dir, "GAME", "data", "B.TXT"))
		if err != nil || string(got) != "alpha" {
			return "", fmt.Errorf("case-insensitive open failed: %v", err)
		}
		ents, _ := os.ReadDir(filepath.Join(dir, "Game", "Data"))
		names := []string{}
		for _, e := range ents {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		return fmt.Sprint(names), nil
	})
	check("file locking", lockTest(dir))
	check("memory-mapped file", mmapTest(dir))
	check("execute .exe from drive", func() (string, error) {
		self, err := os.Executable()
		if err != nil {
			return "", err
		}
		dst := filepath.Join(dir, "Game", "probe-copy.exe")
		b, err := os.ReadFile(self)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(dst, b, 0o755); err != nil {
			return "", err
		}
		out, err := exec.Command(dst, "child").CombinedOutput()
		if err != nil {
			return string(out), err
		}
		if !bytes.Contains(out, []byte("child-ok")) {
			return "", fmt.Errorf("unexpected output %q", out)
		}
		return runtime.GOOS + " process started from the drive", nil
	})
	check("disk free space reported", freeSpace(dir))
	b, _ := json.Marshal(hashes)
	check("save hashes", func() (string, error) { return "", os.WriteFile(hashFile, b, 0o644) })
}

func verifyAll(dir, hashFile string) {
	var hashes map[string]string
	check("load hashes", func() (string, error) {
		b, err := os.ReadFile(hashFile)
		if err != nil {
			return "", err
		}
		return "", json.Unmarshal(b, &hashes)
	})
	check("verify all files after remount", func() (string, error) {
		if len(hashes) == 0 {
			return "", fmt.Errorf("no reference hashes")
		}
		start := time.Now()
		var total int64
		for rel, want := range hashes {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			s, err := fileSum(p)
			if err != nil {
				return "", err
			}
			if s != want {
				return "", fmt.Errorf("%s: content changed", rel)
			}
			if st, err := os.Stat(p); err == nil {
				total += st.Size()
			}
		}
		return fmt.Sprintf("%d files, %s", len(hashes), mbps(total, time.Since(start))), nil
	})
}
