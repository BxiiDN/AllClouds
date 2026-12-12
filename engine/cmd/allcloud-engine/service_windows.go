//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const serviceName = "AllCloudEngine"

func isWindowsService() bool {
	ok, _ := svc.IsWindowsService()
	return ok
}

func serviceDataDir() string {
	pd := os.Getenv("ProgramData")
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, "AllCloud")
}

type handler struct{}

func (handler) Execute(args []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	s <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runEngine(ctx, engineOpts{dataDir: serviceDataDir(), addr: fmt.Sprintf("127.0.0.1:%d", ServicePort), service: true})
	}()
	s <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case err := <-done:
			cancel()
			if err != nil {
				return true, 1
			}
			return false, 0
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				s <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				// safe unmount may take a while: keep telling the SCM we are alive
				s <- svc.Status{State: svc.StopPending, WaitHint: 120000}
				cancel()
				tick := time.NewTicker(5 * time.Second)
				for {
					select {
					case <-done:
						tick.Stop()
						return false, 0
					case <-tick.C:
						s <- svc.Status{State: svc.StopPending, WaitHint: 120000}
					}
				}
			}
		}
	}
}

func runService() {
	if err := svc.Run(serviceName, handler{}); err != nil {
		os.Exit(1)
	}
}

func installService() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	if s, err := m.OpenService(serviceName); err == nil {
		s.Close()
		return nil // already installed
	}
	s, err := m.CreateService(serviceName, exe, mgr.Config{
		DisplayName: "AllCloud Engine",
		Description: "Mounts AllCloud Cloud SSD drives (Google Drive, TeraBox) with WinFsp.",
		StartType:   mgr.StartAutomatic,
	}, "service")
	if err != nil {
		return err
	}
	defer s.Close()
	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 2 * time.Minute},
	}, 24*3600)
	return nil
}

func uninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return nil
	}
	defer s.Close()
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_, _ = s.Control(svc.Stop)
		for i := 0; i < 120; i++ {
			time.Sleep(time.Second)
			if st, err := s.Query(); err != nil || st.State == svc.Stopped {
				break
			}
		}
	}
	return s.Delete()
}

// secureDataDir restricts the service data directory: only SYSTEM and
// Administrators can read credentials and metadata; signed-in users may
// read the ui folder, which holds the address and per-start password of
// the loopback rc API.
func secureDataDir(dir string) {
	run := func(args ...string) { _ = exec.Command("icacls", args...).Run() }
	run(dir, "/inheritance:r", "/grant:r", "*S-1-5-18:(OI)(CI)F", "*S-1-5-32-544:(OI)(CI)F")
	ui := filepath.Join(dir, "ui")
	_ = os.MkdirAll(ui, 0o755)
	run(ui, "/grant", "*S-1-5-32-545:(OI)(CI)RX")
}
