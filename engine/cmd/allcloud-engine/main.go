// Command allcloud-engine runs the AllCloud engine headless. The desktop app
// does not use it (it loads the same engine as allcloud_engine.dll); it is
// used by the automated integration tests and for diagnostics.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/BxiiDN/AllClouds/engine/internal/host"
)

var version = "dev"

func usage() {
	fmt.Fprintf(os.Stderr, `AllCloud engine %s (headless)

Usage:
  allcloud-engine run [--data DIR] [--addr 127.0.0.1:PORT] [--test-store ID=DIR ...]
  allcloud-engine authorize drive [client_id client_secret]
  allcloud-engine version
`, version)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		exitOn(run(os.Args[2:]))
	case "authorize":
		args := os.Args[2:]
		if len(args) < 1 || args[0] != "drive" {
			exitOn(errors.New("usage: authorize drive [client_id client_secret]"))
		}
		var id, secret string
		if len(args) >= 3 {
			id, secret = args[1], args[2]
		}
		blob, err := host.AuthorizeDrive(id, secret)
		exitOn(err)
		fmt.Println(blob)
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

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func defaultDataDir() string {
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return filepath.Join(d, "AllCloud")
	}
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "AllCloud")
}

func run(args []string) error {
	fl := flag.NewFlagSet("run", flag.ExitOnError)
	data := fl.String("data", defaultDataDir(), "data directory")
	addr := fl.String("addr", "127.0.0.1:0", "rc API listen address (loopback only)")
	var tests, cloudTests multiFlag
	fl.Var(&tests, "test-store", "ID=DIR: local folder standing in for a cloud account (tests only)")
	fl.Var(&cloudTests, "test-cloud-files", "ID=DIR: local folder standing in for the account root under Cloud Files (tests only)")
	_ = fl.Parse(args)
	ts := map[string]string{}
	for _, t := range tests {
		if k, v, ok := strings.Cut(t, "="); ok {
			ts[k] = v
		}
	}
	tc := map[string]string{}
	for _, t := range cloudTests {
		if k, v, ok := strings.Cut(t, "="); ok {
			tc[k] = v
		}
	}
	stop := make(chan struct{}, 1)
	if _, err := host.Start(host.Options{DataDir: *data, Addr: *addr, TestStores: ts, TestCloudFiles: tc}, version,
		func() { stop <- struct{}{} }); err != nil {
		return err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sig:
	case <-stop:
	}
	host.Stop()
	return nil
}
