package terabox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rclone/rclone/fs/config/configmap"
)

// The quota endpoint's "free" field is not the remaining space; About must
// report total - used.
func TestAboutUsesTotalMinusUsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/check/login":
			_, _ = w.Write([]byte(`{"errno":0}`))
		case "/api/quota":
			_, _ = w.Write([]byte(`{"errno":0,"total":1209462790553,"used":17932735283,"free":34359738368}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	f, err := NewFs(context.Background(), "tb", "", configmap.Simple{"cookie": "ndus=x", "base_url": srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.(*Fs).About(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(1209462790553 - 17932735283); *u.Free != want {
		t.Fatalf("free = %d, want %d", *u.Free, want)
	}
}
