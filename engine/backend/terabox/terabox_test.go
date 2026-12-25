package terabox

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/object"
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

// Uploads go to the server that the locateupload lookup names; a server that
// refuses (HTTP 403, wrong region) is skipped and the next one is used.
// Errors never contain the query string (it carries the session's jsToken).
func TestUploadUsesLocatedServerAndSkipsRefusingOne(t *testing.T) {
	var badHits, goodHits atomic.Int32
	var created atomic.Value
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/check/login":
			_, _ = w.Write([]byte(`{"errno":0}`))
		case "/locate1":
			_, _ = fmt.Fprintf(w, `{"host":%q}`, srv.URL+"/bad")
		case "/locate2":
			_, _ = fmt.Fprintf(w, `{"server":[%q]}`, srv.URL+"/good")
		case "/api/precreate":
			if r.FormValue("file_limit_switch_v34") != "true" {
				t.Errorf("precreate without file_limit_switch_v34")
			}
			_, _ = w.Write([]byte(`{"errno":0,"uploadid":"up1","return_type":1}`))
		case "/bad/rest/2.0/pcs/superfile2":
			badHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case "/good/rest/2.0/pcs/superfile2":
			goodHits.Add(1)
			if r.URL.Query().Get("uploadid") != "up1" {
				t.Errorf("wrong upload id %q", r.URL.Query().Get("uploadid"))
			}
			file, _, err := r.FormFile("file")
			if err != nil {
				t.Errorf("no file part: %v", err)
				return
			}
			b, _ := io.ReadAll(file)
			sum := md5.Sum(b)
			_, _ = fmt.Fprintf(w, `{"md5":%q}`, hex.EncodeToString(sum[:]))
		case "/api/create":
			created.Store(r.FormValue("block_list") + " " + r.FormValue("size"))
			_, _ = w.Write([]byte(`{"errno":0,"fs_id":7}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oldLoc, oldFb := locateEndpoints, fallbackUploadHosts
	locateEndpoints = func(string) []string { return []string{srv.URL + "/locate1", srv.URL + "/locate2"} }
	fallbackUploadHosts = nil
	defer func() { locateEndpoints, fallbackUploadHosts = oldLoc, oldFb }()

	f, err := NewFs(context.Background(), "tb", "", configmap.Simple{"cookie": "ndus=x", "base_url": srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 5<<20+123)
	for i := range data {
		data[i] = byte(i * 7)
	}
	src := object.NewStaticObjectInfo("AllCloud/x/o/ab/obj", time.Now(), int64(len(data)), true, nil, nil)
	if _, err := f.(*Fs).Put(context.Background(), bytes.NewReader(data), src); err != nil {
		t.Fatal(err)
	}
	if goodHits.Load() != 2 {
		t.Fatalf("parts uploaded to the working server: %d, want 2", goodHits.Load())
	}
	if badHits.Load() != 1 {
		t.Fatalf("refusing server tried %d times, want 1 (it must be moved last)", badHits.Load())
	}
	s1, s2 := md5.Sum(data[:4<<20]), md5.Sum(data[4<<20:])
	want := fmt.Sprintf(`["%s","%s"] %d`, hex.EncodeToString(s1[:]), hex.EncodeToString(s2[:]), len(data))
	if got, _ := created.Load().(string); got != want {
		t.Fatalf("create got %q, want %q", got, want)
	}
}

func TestErrorsDoNotContainQuery(t *testing.T) {
	err := redactErr(&url.Error{Op: "Post", URL: "https://c-jp.terabox.com/rest/2.0/pcs/superfile2?jsToken=SECRET&uploadid=1", Err: errors.New("dial tcp: no such host")})
	if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "?") {
		t.Fatalf("query leaked: %v", err)
	}
	if !strings.Contains(err.Error(), "c-jp.terabox.com/rest/2.0/pcs/superfile2") {
		t.Fatalf("endpoint missing: %v", err)
	}
	he := &httpError{Endpoint: endpointName("https://x.terabox.com/api/precreate?jsToken=SECRET"), Status: 403}
	if strings.Contains(he.Error(), "SECRET") {
		t.Fatalf("query leaked: %v", he)
	}
}
