//go:build linux

package botdesktop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	bdconfig "github.com/lotekrelay/icebath/v2/internal/botdesktop/config"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// starting is a profile with a desktop launcher that is alive and has not published yet, like the launcher an icebath left behind when it
// ended while it waited: the desktop, its configuration, its state folder, and the stand-in launcher, a process in its own session like a
// real launcher.
type starting struct {
	desktop  *Desktop
	cfg      *config.Config
	dir      string
	launcher *exec.Cmd
}

// startingDesktop makes a starting profile. PATH has a stub for every binary the desktop needs, bash among them, so a launcher the
// desktop itself starts ends at once.
func startingDesktop(t *testing.T) *starting {
	t.Helper()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep is not available")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.ManagedDirEnv, filepath.Join(home, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	stubs := filepath.Join(home, "stubs")
	if err := os.MkdirAll(stubs, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range append([]string{"bash"}, Required...) {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", stubs)
	cfg := config.New(home)
	host := terminal.New(cfg, hooks.New(cfg))
	d := New(cfg, host, browser.New(cfg, packages.New(cfg)))
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	profile := cfg.In("default")
	if err := profile.Set(bdconfig.MinFreeMemory, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	dir := StateDir(profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	launcher := exec.Command(sleep, "600")
	launcher.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := launcher.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		launcher.Process.Kill()
		launcher.Wait()
	})
	born, ok := terminal.StartTime(launcher.Process.Pid)
	if !ok {
		t.Fatal("the stand-in launcher has no start time")
	}
	for name, content := range map[string]string{"launcher.pid": fmt.Sprintf("%d %d", launcher.Process.Pid, born), "display": "77"} {
		if err := fsx.Write(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &starting{desktop: d, cfg: profile, dir: dir, launcher: launcher}
}

// publish makes the stand-in launcher publish its desktop on display :77, its environment first and its socket a second later, as a
// launcher's Xvnc and session come up in steps.
func (s *starting) publish(t *testing.T) {
	if err := fsx.Write(filepath.Join(s.dir, "env"), []byte("DISPLAY=:77\nXAUTHORITY="+filepath.Join(s.dir, "Xauthority")+"\n"), 0o600); err != nil {
		t.Error(err)
	}
	time.Sleep(time.Second)
	if err := os.WriteFile(filepath.Join(s.dir, "rfb.sock"), nil, 0o600); err != nil {
		t.Error(err)
	}
}

// TestStartingADesktopWhoseLauncherIsStillStartingWaitsForIt verifies starting a desktop with a launcher that is alive but has not
// published yet waits for that launcher and returns its desktop once it publishes. It starts a single launcher, so another never takes
// over its files, and its bash keeps reading the script it runs.
func TestStartingADesktopWhoseLauncherIsStillStartingWaitsForIt(t *testing.T) {
	s := startingDesktop(t)
	// A closed desktop runs without a state file watcher, which would hold the bubble's clock.
	s.desktop.Close()
	synctest.Test(t, func(t *testing.T) {
		published := make(chan struct{})
		go func() {
			defer close(published)
			time.Sleep(time.Second)
			s.publish(t)
		}()
		began := time.Now()
		st, err := s.desktop.Start(context.Background(), s.cfg, DefaultWait)
		<-published
		if err != nil {
			t.Fatalf("starting a desktop whose launcher is still starting failed: %v", err)
		}
		if waited := time.Since(began); waited < 2*time.Second {
			t.Errorf("the start took the desktop as published after %s, before its socket was there at 2s", waited)
		}
		if !st.Running || st.Display != ":77" || st.PID != s.launcher.Process.Pid {
			t.Errorf("starting a desktop whose launcher is still starting gave running %v on %q by launcher %d, want the launcher %d's "+
				"desktop on :77", st.Running, st.Display, st.PID, s.launcher.Process.Pid)
		}
	})
	if fsx.Lexists(filepath.Join(s.dir, "launcher.sh")) {
		t.Errorf("starting a desktop whose launcher is still starting wrote a launcher script for a second launcher")
	}
	if l, ok := live(s.cfg); !ok || l.pid != s.launcher.Process.Pid {
		t.Errorf("starting a desktop whose launcher is still starting left launcher %d recorded, alive %v, want launcher %d", l.pid, ok,
			s.launcher.Process.Pid)
	}
}

// TestALauncherThatNeverPublishesIsStopped verifies a launcher still starting that does not publish within the wait, with its
// environment or its socket and not both, is stopped and its files removed. The start fails the way it fails for a launcher the desktop
// starts itself, and never starts another launcher.
func TestALauncherThatNeverPublishesIsStopped(t *testing.T) {
	for _, half := range []string{"env", "rfb.sock"} {
		s := startingDesktop(t)
		s.desktop.Close()
		if err := os.WriteFile(filepath.Join(s.dir, half), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		var err error
		synctest.Test(t, func(t *testing.T) {
			_, err = s.desktop.Start(context.Background(), s.cfg, 2*time.Second)
		})
		if _, failed := errors.AsType[*launchError](err); !failed || !strings.Contains(fmt.Sprint(err), "did not start within") {
			t.Errorf("with only %s, starting a desktop whose launcher never publishes ended with %v, want a launch that did not start in "+
				"time", half, err)
		}
		s.launcher.Wait()
		if status, ok := s.launcher.ProcessState.Sys().(syscall.WaitStatus); !ok || !status.Signaled() {
			t.Errorf("with only %s, the launcher ended with %v without publishing, want it stopped by a signal", half,
				s.launcher.ProcessState)
		}
		for _, name := range []string{"launcher.pid", "env", "rfb.sock", "display", "launcher.sh"} {
			if fsx.Lexists(filepath.Join(s.dir, name)) {
				t.Errorf("with only %s, starting a desktop whose launcher never publishes left %s", half, name)
			}
		}
	}
}

// TestALauncherThatEndsWhileWaitedForIsReplaced verifies a launcher still starting that ends while the start waits for it leaves the start
// to a new launcher, which the desktop starts and reaps itself (here a stub that ends at once). The new launcher's script replaces the old
// one in one step: a bash still reading the old script, which is how bash runs a script, keeps reading the old one. The new launcher runs outside a synctest bubble, since
// starting it touches the terminal's own goroutines. The stand-in ends whether the start is already waiting for it or not, and either
// way a new launcher starts.
func TestALauncherThatEndsWhileWaitedForIsReplaced(t *testing.T) {
	s := startingDesktop(t)
	const old = "# the script a running bash reads\n"
	script := filepath.Join(s.dir, "launcher.sh")
	if err := os.WriteFile(script, []byte(old), 0o700); err != nil {
		t.Fatal(err)
	}
	reading, err := os.Open(script)
	if err != nil {
		t.Fatal(err)
	}
	defer reading.Close()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		time.Sleep(200 * time.Millisecond)
		s.launcher.Process.Kill()
		s.launcher.Wait()
	}()
	_, err = s.desktop.Start(context.Background(), s.cfg, DefaultWait)
	<-ended
	if _, failed := errors.AsType[*launchError](err); !failed || !strings.Contains(fmt.Sprint(err), "exited during startup") {
		t.Errorf("a start whose waited-for launcher ended ended with %v, want the new launcher's own end", err)
	}
	if data, err := os.ReadFile(script); err != nil || !bytes.Equal(data, launcherScript) {
		t.Errorf("a start whose waited-for launcher ended left a launcher script of %d bytes (%v), want the launcher", len(data), err)
	}
	if kept, err := io.ReadAll(reading); err != nil || string(kept) != old {
		t.Errorf("a bash reading the old launcher script read %d bytes starting %q (%v) after a new launcher started, want the old script "+
			"whole", len(kept), kept[:min(len(kept), 20)], err)
	}
}
