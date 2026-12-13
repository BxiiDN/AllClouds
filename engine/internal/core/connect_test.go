package core

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
)

var (
	ctxMu    sync.Mutex
	ctxSeen  []context.Context
	errProbe = errors.New("ctxprobe backend: records the context only")
)

func init() {
	fs.Register(&fs.RegInfo{
		Name: "ctxprobe",
		NewFs: func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
			ctxMu.Lock()
			ctxSeen = append(ctxSeen, ctx)
			ctxMu.Unlock()
			return nil, errProbe
		},
	})
}

// Backends such as Google Drive keep the NewFs context for OAuth token
// refreshes. If connect cancels it when it returns, every refresh an hour
// later fails with "context canceled" and the account goes offline.
func TestConnectKeepsBackendContextAlive(t *testing.T) {
	m, err := New(Options{DataDir: t.TempDir(), TestStores: map[string]string{"acct": ":ctxprobe:"}})
	if err != nil {
		t.Fatal(err)
	}
	m.accounts["acct"] = &accountRT{cfg: AccountConfig{ID: "acct", Provider: "test"}}
	if err := m.connect("acct"); !errors.Is(err, errProbe) {
		t.Fatalf("connect: %v", err)
	}
	ctxMu.Lock()
	defer ctxMu.Unlock()
	if len(ctxSeen) == 0 {
		t.Fatal("backend was not created")
	}
	for _, c := range ctxSeen {
		if c.Err() != nil {
			t.Fatalf("backend context was cancelled after connect returned: %v", c.Err())
		}
	}
	m.cancel()
}
