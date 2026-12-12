//go:build windows

package core

import "syscall"

var procGetLogicalDrives = syscall.NewLazyDLL("kernel32.dll").NewProc("GetLogicalDrives")

// inUse reports whether a drive letter is taken.
func inUse(letter string) bool {
	mask, _, _ := procGetLogicalDrives.Call()
	return mask&(1<<uint(letter[0]-'A')) != 0
}

// FreeLetters lists unused letters D-Z.
func FreeLetters() []string {
	mask, _, _ := procGetLogicalDrives.Call()
	out := []string{}
	for c := 'D'; c <= 'Z'; c++ {
		if mask&(1<<uint(c-'A')) == 0 {
			out = append(out, string(c))
		}
	}
	return out
}
