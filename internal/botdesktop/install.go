package botdesktop

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// NoSudo indicates installation requires root but sudo is unavailable.
const NoSudo = -2

// Cancelled indicates the user cancelled the sudo password prompt.
const Cancelled = -1

// Maximum duration for package installation.
const installTimeout = 15 * time.Minute

// InstallBusy indicates another install is already running for the profile.
type InstallBusy struct{ Message string }

func (e *InstallBusy) Error() string { return e.Message }

// Claim acquires the per-profile install lock across processes, returning InstallBusy if already locked.
func (d *Desktop) Claim(cfg *config.Config) error {
	key := cfg.ProfileDir(cfg.Profile())
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.installing[key] != nil {
		return &InstallBusy{"an install is already running for this profile"}
	}
	if err := os.MkdirAll(StateDir(cfg), 0o700); err != nil {
		return err
	}
	release, ok, err := fsx.TryLock(filepath.Join(StateDir(cfg), "install.lock"))
	if err != nil {
		return err
	}
	if !ok {
		return &InstallBusy{"an install is already running for this profile (another process)"}
	}
	d.installing[key] = release
	return nil
}

func (d *Desktop) unclaim(cfg *config.Config) {
	key := cfg.ProfileDir(cfg.Profile())
	d.mu.Lock()
	release := d.installing[key]
	delete(d.installing, key)
	d.mu.Unlock()
	if release != nil {
		release()
	}
}

// Installed describes the outcome of a desktop package installation.
type Installed struct {
	Code   int
	Reason string
	Log    string
}

// Maximum bytes of package manager output retained for failure logs.
const outputKept = 2 << 20

// Install installs desktop dependencies using the system package manager and streams output lines.
func (d *Desktop) Install(ctx context.Context, cfg *config.Config, claimed bool, password func() (string, error),
	line func(string)) (Installed, error) {
	if !claimed {
		if err := d.Claim(cfg); err != nil {
			return Installed{}, err
		}
	}
	defer d.unclaim(cfg)
	if !Supported() {
		return Installed{}, errors.New("The agent desktop is only supported on Linux.")
	}
	command := InstallCommand()
	if command == "" {
		return Installed{}, errors.New("No supported package manager found (apt-get, dnf, or pacman).")
	}
	vars := d.terminal.ChildEnv(cfg, map[string]string{"DEBIAN_FRONTEND": "noninteractive", "LC_ALL": "C.UTF-8"})
	env := proc.Environ(vars)
	// Look up binaries on the install PATH.
	program := func(name string) string { return packages.Which(name, vars["PATH"]) }
	argv := strings.Fields(command)
	stdin := ""
	if argv[0] == "sudo" {
		if program("sudo") == "" {
			return Installed{Code: NoSudo, Reason: "Root privileges are required and sudo is missing. Run as root: " +
				strings.TrimPrefix(command, "sudo ")}, nil
		}
		check, cancel := context.WithTimeout(ctx, 3*time.Second)
		probe := exec.CommandContext(check, program("sudo"), "-n", "true")
		probe.Env = env
		free := probe.Run() == nil
		cancel()
		if !free {
			// A configured password, even the empty one, is piped without asking; otherwise the cached one, then a prompt.
			given, configured := terminal.SudoConfigured(cfg)
			if !configured {
				if given = d.terminal.SudoKnown(cfg, ""); given == "" {
					var err error
					if given, err = password(); err != nil {
						return Installed{}, err
					}
				}
				if given == "" {
					return Installed{Code: Cancelled, Reason: "Installation cancelled: no sudo password provided."}, nil
				}
			}
			argv = append([]string{"sudo", "-S", "-p", ""}, argv[1:]...)
			stdin = given + "\n"
		}
	}
	cmd := exec.Command(cmp.Or(program(argv[0]), argv[0]), argv[1:]...)
	cmd.Env = env
	cmd.SysProcAttr = sessionAttr()
	cmd.Stdin = strings.NewReader(stdin)
	cmd.WaitDelay = 10 * time.Second
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		return Installed{}, err
	}
	done := make(chan int, 1)
	go func() {
		err := cmd.Wait()
		writer.Close()
		done <- exitOf(cmd, err)
	}()
	var mu sync.Mutex
	var output []string
	kept := 0
	read := make(chan struct{})
	go func() {
		defer close(read)
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 64<<10), 1<<20)
		for scanner.Scan() {
			text := strings.ToValidUTF8(scanner.Text(), "�")
			mu.Lock()
			if kept < outputKept {
				output, kept = append(output, text), kept+len(text)+1
			}
			mu.Unlock()
			line(text)
		}
		// A line too long to scan stops the scanner; the rest is drained so the installer never blocks on a full pipe.
		if err := scanner.Err(); err != nil {
			line("Installer output could not be read past this point: " + err.Error())
			io.Copy(io.Discard, reader)
		}
	}()
	// Build the install result and log failures.
	end := func(code int, reason string) Installed {
		if code == 0 {
			keepInstalled(cfg)
			return Installed{}
		}
		mu.Lock()
		printed := slices.Clone(output)
		mu.Unlock()
		// Clear cached sudo credentials if sudo rejected them.
		d.terminal.SudoRefused(cfg, "", strings.Join(printed, "\n"))
		return Installed{Code: code, Reason: cmp.Or(reason, failure(printed, code)), Log: packages.Keep(cfg, "agent-desktop", "$ "+command+"\n"+
			strings.Join(printed, "\n"))}
	}
	select {
	case code := <-done:
		<-read
		return end(code, ""), nil
	case <-time.After(installTimeout):
	case <-ctx.Done():
	}
	// Terminate the entire install process group, including root-owned package managers.
	pid := cmd.Process.Pid
	code, exited := -9, false
	for _, round := range []struct {
		force bool
		grace time.Duration
	}{{false, 5 * time.Second}, {true, time.Second}} {
		terminal.SignalGroup(pid, round.force)
		if !exited {
			select {
			case code = <-done:
				exited = true
			case <-time.After(round.grace):
			}
		}
		if exited && terminal.GroupGone(pid) {
			break
		}
	}
	if exited {
		<-read
	}
	return end(code, fmt.Sprintf("Installation stopped after %s. The package manager may still be running as root.",
		strs.Span(installTimeout))), nil
}

// failure extracts a user-facing error summary from package manager output or the exit code.
func failure(output []string, code int) string {
	for _, line := range slices.Backward(output) {
		text := strings.TrimSpace(line)
		lower := strings.ToLower(text)
		switch {
		case strings.Contains(lower, "incorrect password") || strings.HasPrefix(lower, "sorry, try again"):
			return "Incorrect sudo password."
		case strings.HasPrefix(text, "E: "):
			return "Package manager error: " + strs.Sentence(strings.TrimSpace(text[len("E: "):]))
		case strings.HasPrefix(lower, "error:"):
			return "Package manager error: " + strs.Sentence(strings.TrimSpace(text[len("error:"):]))
		}
	}
	return fmt.Sprintf("Package manager exited with code %d.", code)
}

// exitOf returns the process exit code or negated signal number.
func exitOf(cmd *exec.Cmd, err error) int {
	if err == nil {
		return 0
	}
	if _, exited := errors.AsType[*exec.ExitError](err); !exited {
		return 1
	}
	return proc.ExitCode(cmd.ProcessState)
}

// installedRecord stores the package manager and installed desktop packages in the config directory.
const installedRecord = "bot-desktop-packages.txt"

// keepInstalled records installed desktop packages so uninstall can list them.
func keepInstalled(cfg *config.Config) {
	manager := Manager()
	if manager == "" {
		return
	}
	lines := append([]string{manager}, Packages()[manager]...)
	if err := fsx.Write(filepath.Join(cfg.Dir(), installedRecord), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		log.Warn().Err(err).Msg("Failed to record installed agent desktop packages for uninstall")
	}
}

// InstalledPackages returns the recorded package manager and desktop packages if still present on the system.
func InstalledPackages(cfg *config.Config) (string, []string, bool) {
	data, err := os.ReadFile(filepath.Join(cfg.Dir(), installedRecord))
	if err != nil || len(Missing()) > 0 {
		return "", nil, false
	}
	lines := strings.Fields(string(data))
	if len(lines) < 2 {
		return "", nil, false
	}
	return lines[0], lines[1:], true
}
