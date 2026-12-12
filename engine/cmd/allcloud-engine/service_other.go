//go:build !windows

package main

import (
	"errors"
	"os"
)

func isWindowsService() bool { return false }

func runService() {
	os.Stderr.WriteString("the service mode is only available on Windows\n")
	os.Exit(1)
}

func installService() error   { return errors.New("only on Windows") }
func uninstallService() error { return errors.New("only on Windows") }
func secureDataDir(string)    {}
