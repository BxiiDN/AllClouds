// Package host runs the AllCloud engine inside a process: the desktop app
// loads it as a DLL (cmd/allcloud-dll); cmd/allcloud-engine runs it as a
// headless command for automated tests.
package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	// backends
	_ "github.com/BxiiDN/AllClouds/engine/backend/terabox"
	_ "github.com/rclone/rclone/backend/drive"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/union"

	"github.com/BxiiDN/AllClouds/engine/internal/core"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/log"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/fs/rc/rcserver"
)

// Options configure the engine.
type Options struct {
	DataDir        string            `json:"dataDir"`
	Addr           string            `json:"addr"`           // default 127.0.0.1:0
	TestStores     map[string]string `json:"testStores"`     // automated tests only
	TestCloudFiles map[string]string `json:"testCloudFiles"` // automated tests only
}

// Info tells the caller how to reach the local rc API.
type Info struct {
	URL  string `json:"url"`
	User string `json:"user"`
	Pass string `json:"pass"`
}

var (
	mu      sync.Mutex
	running *engine
	initMu  sync.Once
	initErr error
)

type engine struct {
	m    *core.Manager
	srv  *rcserver.Server
	done chan struct{}
	once sync.Once
}

func globalInit() error {
	initMu.Do(func() { initErr = fs.GlobalOptionsInit() })
	return initErr
}

// Start starts the engine (once per process) and returns the rc address.
// shutdownHook is called when a client asks the engine to stop.
func Start(o Options, version string, shutdownHook func()) (Info, error) {
	mu.Lock()
	defer mu.Unlock()
	if running != nil {
		return Info{}, errors.New("engine already running")
	}
	if o.Addr == "" {
		o.Addr = "127.0.0.1:0"
	}
	if !strings.HasPrefix(o.Addr, "127.0.0.1:") {
		return Info{}, errors.New("the rc API may only listen on 127.0.0.1")
	}
	if err := os.MkdirAll(filepath.Join(o.DataDir, "logs"), 0o700); err != nil {
		return Info{}, err
	}
	if err := globalInit(); err != nil {
		return Info{}, err
	}
	core.Version = version
	log.Opt.File = filepath.Join(o.DataDir, "logs", "engine.log")
	log.Opt.MaxSize = 5 * fs.Mebi
	log.Opt.MaxBackups = 3
	log.InitLogging()
	ci := fs.GetConfig(context.Background())
	ci.LogLevel = fs.LogLevelInfo
	ci.UserAgent = "AllCloud/" + version
	fs.Logf(nil, "AllCloud engine %s starting (data %s)", version, o.DataDir)

	m, err := core.New(core.Options{DataDir: o.DataDir, TestStores: o.TestStores, TestCloudFiles: o.TestCloudFiles})
	if err != nil {
		return Info{}, err
	}
	e := &engine{m: m, done: make(chan struct{})}
	core.RegisterRC(m, func() {
		if shutdownHook != nil {
			shutdownHook()
		}
	})
	pass := make([]byte, 24)
	if _, err := rand.Read(pass); err != nil {
		return Info{}, err
	}
	opt := rc.Opt
	opt.Enabled = true
	opt.HTTP.ListenAddr = []string{o.Addr}
	opt.Auth.BasicUser = "allcloud"
	opt.Auth.BasicPass = hex.EncodeToString(pass)
	opt.NoAuth = false
	opt.WebUI = false
	opt.Serve = false
	srv, err := rcserver.Start(context.Background(), &opt)
	if err != nil {
		return Info{}, fmt.Errorf("starting rc API: %w", err)
	}
	urls := srv.URLs()
	if len(urls) == 0 {
		return Info{}, errors.New("rc API did not report its address")
	}
	e.srv = srv
	running = e
	info := Info{URL: strings.TrimRight(urls[0], "/"), User: opt.Auth.BasicUser, Pass: opt.Auth.BasicPass}
	// the headless test command and diagnostics read this file
	_ = writeUIInfo(o.DataDir, info)
	fs.Logf(nil, "rc API listening on %s", info.URL)
	go m.Start()
	return info, nil
}

// Stop unmounts every drive safely (uploading pending data) and stops the
// rc API. It is safe to call more than once.
func Stop() {
	mu.Lock()
	e := running
	mu.Unlock()
	if e == nil {
		return
	}
	e.once.Do(func() {
		fs.Logf(nil, "shutting down: unmounting drives and uploading pending data")
		e.m.Shutdown()
		_ = e.srv.Shutdown()
		fs.Logf(nil, "stopped")
		close(e.done)
	})
	mu.Lock()
	running = nil
	mu.Unlock()
}

func writeUIInfo(dataDir string, info Info) error {
	dir := filepath.Join(dataDir, "ui")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(info)
	tmp := filepath.Join(dir, "rc.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "rc.json"))
}

var authMu sync.Mutex

// AuthorizeDrive runs rclone's Google OAuth flow with the full drive scope
// (needed to show the files already in the account under \Cloud Files)
// in the user's default browser and returns the encoded result blob that
// allcloud/account/add accepts as "authblob".
func AuthorizeDrive(clientID, clientSecret string) (string, error) {
	authMu.Lock()
	defer authMu.Unlock()
	if err := globalInit(); err != nil {
		return "", err
	}
	m := configmap.Simple{"scope": "drive"}
	if clientID != "" && clientSecret != "" {
		m["client_id"], m["client_secret"] = clientID, clientSecret
	}
	blob, err := m.Encode()
	if err != nil {
		return "", err
	}
	// config.Authorize prints its result; capture stdout for the duration
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	old := os.Stdout
	os.Stdout = w
	outc := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		outc <- string(b)
	}()
	aerr := config.Authorize(context.Background(), []string{"drive", blob}, false, "")
	os.Stdout = old
	_ = w.Close()
	out := <-outc
	_ = r.Close()
	if aerr != nil {
		return "", aerr
	}
	const start, end = "Paste the following into your remote machine --->", "<---End paste"
	a, b := strings.Index(out, start), strings.Index(out, end)
	if a < 0 || b < a {
		return "", errors.New("Google sign-in did not complete")
	}
	return strings.TrimSpace(out[a+len(start) : b]), nil
}
