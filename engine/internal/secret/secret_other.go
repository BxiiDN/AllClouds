//go:build !windows

package secret

import "os"

// On non-Windows systems (used only for CI tests) secrets are only stored if
// ALLCLOUD_INSECURE_TEST_SECRETS=1, and then without encryption.
func protect(data []byte) ([]byte, error) {
	if os.Getenv("ALLCLOUD_INSECURE_TEST_SECRETS") != "1" {
		return nil, ErrUnavailable
	}
	return append([]byte("TEST:"), data...), nil
}

func unprotect(data []byte) ([]byte, error) {
	if os.Getenv("ALLCLOUD_INSECURE_TEST_SECRETS") != "1" || len(data) < 5 || string(data[:5]) != "TEST:" {
		return nil, ErrUnavailable
	}
	return data[5:], nil
}
