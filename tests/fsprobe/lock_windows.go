//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	k32            = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx = k32.NewProc("LockFileEx")
	procUnlockFile = k32.NewProc("UnlockFileEx")
	procGetFreeEx  = k32.NewProc("GetDiskFreeSpaceExW")
)

const (
	lockfileExclusive       = 2
	lockfileFailImmediately = 1
)

func lockRange(f *os.File, off, n uint32) error {
	var ov syscall.Overlapped
	ov.Offset = off
	r, _, err := procLockFileEx.Call(f.Fd(), lockfileExclusive|lockfileFailImmediately, 0, uintptr(n), 0, uintptr(unsafe.Pointer(&ov)))
	if r == 0 {
		return err
	}
	return nil
}

func unlockRange(f *os.File, off, n uint32) error {
	var ov syscall.Overlapped
	ov.Offset = off
	r, _, err := procUnlockFile.Call(f.Fd(), 0, uintptr(n), 0, uintptr(unsafe.Pointer(&ov)))
	if r == 0 {
		return err
	}
	return nil
}

func lockTest(dir string) func() (string, error) {
	return func() (string, error) {
		p := filepath.Join(dir, "Game", "save.lock")
		if err := os.WriteFile(p, make([]byte, 8192), 0o644); err != nil {
			return "", err
		}
		a, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			return "", err
		}
		defer a.Close()
		b, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			return "", err
		}
		defer b.Close()
		if err := lockRange(a, 0, 4096); err != nil {
			return "", fmt.Errorf("first lock: %v", err)
		}
		if err := lockRange(b, 0, 4096); err == nil {
			return "", fmt.Errorf("conflicting byte-range lock was granted")
		}
		if err := lockRange(b, 4096, 4096); err != nil {
			return "", fmt.Errorf("non-overlapping lock refused: %v", err)
		}
		if err := unlockRange(a, 0, 4096); err != nil {
			return "", err
		}
		if err := lockRange(b, 0, 4096); err != nil {
			return "", fmt.Errorf("lock after unlock refused: %v", err)
		}
		// share mode: exclusive open must block a second writer
		h, err := syscall.CreateFile(syscall.StringToUTF16Ptr(p), syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, 0, 0)
		if err == nil {
			syscall.CloseHandle(h)
			return "", fmt.Errorf("exclusive open succeeded while file is open")
		}
		return "byte-range locks and share modes enforced", nil
	}
}

func mmapTest(dir string) func() (string, error) {
	return func() (string, error) {
		p := filepath.Join(dir, "Game", "mapped.bin")
		const size = 8 << 20
		f, err := os.Create(p)
		if err != nil {
			return "", err
		}
		if err := f.Truncate(size); err != nil {
			f.Close()
			return "", err
		}
		h, err := syscall.CreateFileMapping(syscall.Handle(f.Fd()), nil, syscall.PAGE_READWRITE, 0, size, nil)
		if err != nil {
			f.Close()
			return "", fmt.Errorf("CreateFileMapping: %v", err)
		}
		addr, err := syscall.MapViewOfFile(h, syscall.FILE_MAP_WRITE, 0, 0, size)
		if err != nil {
			syscall.CloseHandle(h)
			f.Close()
			return "", fmt.Errorf("MapViewOfFile: %v", err)
		}
		mem := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(nil), addr)), size)
		for i := 0; i < size; i += 4096 {
			mem[i] = byte(i / 4096)
		}
		_ = syscall.FlushViewOfFile(addr, size)
		_ = syscall.UnmapViewOfFile(addr)
		syscall.CloseHandle(h)
		f.Close()
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		for i := 0; i < size; i += 4096 {
			if b[i] != byte(i/4096) {
				return "", fmt.Errorf("mapped write not visible at %d", i)
			}
		}
		return "8 MiB written through a mapping and read back", nil
	}
}

func freeSpace(dir string) func() (string, error) {
	return func() (string, error) {
		var free, total, totalFree uint64
		r, _, err := procGetFreeEx.Call(uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(dir))),
			uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&total)), uintptr(unsafe.Pointer(&totalFree)))
		if r == 0 {
			return "", err
		}
		if total == 0 {
			return "", fmt.Errorf("drive reports zero capacity")
		}
		return fmt.Sprintf("total %.1f GB, free %.1f GB", float64(total)/1e9, float64(free)/1e9), nil
	}
}
