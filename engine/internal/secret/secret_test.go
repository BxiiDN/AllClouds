package secret

import (
	"bytes"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Setenv("ALLCLOUD_INSECURE_TEST_SECRETS", "1")
	}
	p := filepath.Join(t.TempDir(), "s.bin")
	want := []byte(`{"access_token":"x","refresh_token":"y"}`)
	if err := WriteFile(p, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFile(p)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %q %v", got, err)
	}
	if runtime.GOOS == "windows" {
		raw, _ := Protect(want)
		if bytes.Contains(raw, []byte("refresh_token")) {
			t.Fatal("DPAPI output contains plaintext")
		}
	}
}
