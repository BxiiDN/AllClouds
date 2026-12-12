// Command allcloud-engine is the AllCloud background engine: it runs the
// Cloud SSD drives (blockfs over rclone backends, mounted with WinFsp) and
// the local, authenticated rclone remote control API used by the app.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	_ "github.com/BxiiDN/AllClouds/engine/backend/terabox"
	"github.com/BxiiDN/AllClouds/engine/internal/core"
	_ "github.com/rclone/rclone/backend/drive"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/union"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/log"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/fs/rc/rcserver"
)

var version = "dev"

// ServicePort is the fixed loopback port of the service's rc API.
const ServicePort = 47391

func usage() {
	fmt.Fprintf(os.Stderr, `AllCloud engine %s

Usage:
  allcloud-engine run [--data DIR] [--addr 127.0.0.1:PORT]   run in the foreground (portable mode)
  allcloud-engine service                                    entry point used by the Windows service
  allcloud-engine install-service | uninstall-service        (administrator)
  allcloud-engine authorize drive [client_id client_secret]  Google sign-in in the user's browser
  allcloud-engine version
`, version)
}

func main() {
	core.Version = version
	if len(os.Args) < 2 {
		if isWindowsService() {
			runService()
			return
		}
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		runForeground(os.Args[2:])
	case "service":
		runService()
	case "install-service":
		exitOn(installService())
	case "uninstall-service":
		exitOn(uninstallService())
	case "authorize":
		exitOn(authorize(os.Args[2:]))
	case "version":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
}

func exitOn(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// authorize runs rclone's OAuth flow for Google Drive with the drive.file
// scope (AllCloud can only see files it created). It opens the browser of
// the signed-in user and prints the result between markers on stdout; the
// app passes it to the engine. Nothing is written to disk.
func authorize(args []string) error {
	if len(args) < 1 || args[0] != "drive" {
		return errors.New("usage: authorize drive [client_id client_secret]")
	}
	if err := fs.GlobalOptionsInit(); err != nil {
		return err
	}
	m := configmap.Simple{"scope": "drive.file"}
	if len(args) >= 3 {
		m["client_id"], m["client_secret"] = args[1], args[2]
	}
	blob, err := m.Encode()
	if err != nil {
		return err
	}
	return config.Authorize(context.Background(), []string{"drive", blob}, false, "")
}

type engineOpts struct {
	dataDir    string
	addr       string
	service    bool
	testStores map[string]string
}

func defaultUserDataDir() string {
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return filepath.Join(d, "AllCloud")
	}
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "AllCloud")
}

func runForeground(args []string) {
	fl := flag.NewFlagSet("run", flag.ExitOnError)
	data := fl.String("data", defaultUserDataDir(), "data directory (config, encrypted credentials, metadata)")
	addr := fl.String("addr", "127.0.0.1:0", "rc API listen address (loopback only)")
	var tests multiFlag
	fl.Var(&tests, "test-store", "ID=DIR: use a local folder as a stand-in cloud account (automated tests only)")
	_ = fl.Parse(args)
	ts := map[string]string{}
	for _, t := range tests {
		k, v, ok := strings.Cut(t, "=")
		if ok {
			ts[k] = v
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	exitOn(runEngine(ctx, engineOpts{dataDir: *data, addr: *addr, testStores: ts}))
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// runEngine runs until ctx is cancelled or allcloud/shutdown is called.
func runEngine(ctx context.Context, o engineOpts) error {
	if !strings.HasPrefix(o.addr, "127.0.0.1:") && !strings.HasPrefix(o.addr, "localhost:") {
		return errors.New("the rc API may only listen on 127.0.0.1")
	}
	if err := os.MkdirAll(filepath.Join(o.dataDir, "logs"), 0o700); err != nil {
		return err
	}
	if o.service {
		secureDataDir(o.dataDir)
	}
	if err := fs.GlobalOptionsInit(); err != nil {
		return err
	}
	log.Opt.File = filepath.Join(o.dataDir, "logs", "engine.log")
	log.Opt.MaxSize = 5 * fs.Mebi
	log.Opt.MaxBackups = 3
	log.InitLogging()
	ci := fs.GetConfig(context.Background())
	ci.LogLevel = fs.LogLevelInfo
	ci.UserAgent = "AllCloud/" + version
	fs.Logf(nil, "AllCloud engine %s starting (data %s)", version, o.dataDir)

	m, err := core.New(core.Options{DataDir: o.dataDir, TestStores: o.testStores})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var once sync.Once
	stop := func() { once.Do(cancel) }
	core.RegisterRC(m, stop)

	pass := make([]byte, 24)
	if _, err := rand.Read(pass); err != nil {
		return err
	}
	opt := rc.Opt
	opt.Enabled = true
	opt.HTTP.ListenAddr = []string{o.addr}
	opt.Auth.BasicUser = "allcloud"
	opt.Auth.BasicPass = hex.EncodeToString(pass)
	opt.NoAuth = false
	opt.WebUI = false
	opt.Serve = false
	srv, err := rcserver.Start(context.Background(), &opt)
	if err != nil {
		return fmt.Errorf("starting rc API: %w", err)
	}
	urls := srv.URLs()
	if len(urls) == 0 {
		return errors.New("rc API did not report its address")
	}
	// The app reads the address and the per-start credentials from here.
	if err := writeUIInfo(o.dataDir, map[string]any{"url": urls[0], "user": opt.Auth.BasicUser,
		"pass": opt.Auth.BasicPass, "pid": os.Getpid(), "version": version, "service": o.service}); err != nil {
		return err
	}
	fs.Logf(nil, "rc API listening on %s", urls[0])
	go m.Start()
	<-ctx.Done()
	fs.Logf(nil, "shutting down: unmounting drives and uploading pending data")
	m.Shutdown()
	_ = srv.Shutdown()
	_ = os.Remove(filepath.Join(o.dataDir, "ui", "rc.json"))
	fs.Logf(nil, "stopped")
	return nil
}

func writeUIInfo(dataDir string, v map[string]any) error {
	dir := filepath.Join(dataDir, "ui")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "rc.json.tmp")
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "rc.json"))
}
