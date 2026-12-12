// Package secret encrypts small secrets (OAuth tokens, session cookies)
// before they are written to disk. On Windows it uses DPAPI, so only the
// account that encrypted the data (the AllCloud service account) can
// decrypt it. Plaintext secrets are never written to disk.
package secret

import (
	"errors"
	"os"
	"path/filepath"
)

// ErrUnavailable is returned where no OS protection exists.
var ErrUnavailable = errors.New("secret protection is not available on this platform")

// entropy binds encrypted blobs to AllCloud.
var entropy = []byte("AllCloud/secret/v1")

// Protect encrypts data.
func Protect(data []byte) ([]byte, error) { return protect(data) }

// Unprotect decrypts data produced by Protect.
func Unprotect(data []byte) ([]byte, error) { return unprotect(data) }

// WriteFile encrypts data and writes it atomically.
func WriteFile(path string, data []byte) error {
	enc, err := Protect(data)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, enc, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadFile reads and decrypts a file written by WriteFile.
func ReadFile(path string) ([]byte, error) {
	enc, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Unprotect(enc)
}
