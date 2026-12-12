//go:build !windows

package core

func inUse(letter string) bool { return false }

// FreeLetters lists letters (no drive letters outside Windows).
func FreeLetters() []string { return []string{"X", "Y", "Z"} }
