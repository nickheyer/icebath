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

// Exit code of an install on a host without root or sudo, the command to run as root said through the lines
const NoSudo = -2

// Exit code of an install the user gave no sudo password for
const Cancelled = -1

// Longest the package install may run
const installTimeout = 15 * time.Minute

// Refusal of an install while another holds the profile's slot
type InstallBusy struct{ Message string }

func (e *InstallBusy) Error() string { return e.Message }

// Takes the install slot of the profile, in this process and across processes, InstallBusy when another holds it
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

// How an install ended: its exit code, and when it failed why in words and the file in the profile's logs folder that keeps all the package
// manager printed
type Installed struct {
	Code   int
	Reason string
	Log    string
}

// Most of the package manager's output an install keeps for the log of a failure
const outputKept = 2 << 20

// Install installs the screen's packages with the distribution's package manager under the profile's slot, claiming the slot unless the
// caller already claimed it, and asks for the sudo password when sudo requires a password. Each output line from the package manager is
// passed to line as progress, and the full output is saved in the profile's logs folder when the install fails
func (d *Desktop) Install(ctx context.Context, cfg *config.Config, claimed bool, password func() (string, error),
	line func(string)) (Installed, error) {
	if !claimed {
		if err := d.Claim(cfg); err != nil {
			return Installed{}, err
		}
	}
	defer d.unclaim(cfg)
	if !Supported() {
		return Installed{}, errors.New("The agent desktop works only when icebath runs on Linux.")
	}
	command := InstallCommand()
	if command == "" {
		return Installed{}, errors.New("This computer has none of the package managers that can install the agent desktop: apt-get, dnf or pacman.")
	}
	vars := d.terminal.ChildEnv(cfg, map[string]string{"DEBIAN_FRONTEND": "noninteractive", "LC_ALL": "C.UTF-8"})
	env := proc.Environ(vars)
	// Program of the name on the search path the install runs with
	program := func(name string) string { return packages.Which(name, vars["PATH"]) }
	argv := strings.Fields(command)
	stdin := ""
	if argv[0] == "sudo" {
		if program("sudo") == "" {
			return Installed{Code: NoSudo, Reason: "The install needs root, and this computer has no sudo. Run this as root: " +
				strings.TrimPrefix(command, "sudo ")}, nil
		}
		check, cancel := context.WithTimeout(ctx, 3*time.Second)
		probe := exec.CommandContext(check, program("sudo"), "-n", "true")
		probe.Env = env
		free := probe.Run() == nil
		cancel()
		if !free {
			// The password Sudo of the settings keeps, or one given before for the profile's own work, goes before the install asks
			given := d.terminal.SudoKnown(cfg, "")
			if given == "" {
				var err error
				if given, err = password(); err != nil {
					return Installed{}, err
				}
			}
			if given == "" {
				return Installed{Code: Cancelled, Reason: "The install was cancelled, because no sudo password was given."}, nil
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
	}()
	// What the install ends with: its code, and for a failure why and the log of all it printed
	end := func(code int, reason string) Installed {
		if code == 0 {
			keepInstalled(cfg)
			return Installed{}
		}
		mu.Lock()
		printed := slices.Clone(output)
		mu.Unlock()
		// A password given before that sudo turned down is forgotten, so the next install asks again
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
	// The whole session of the install goes, the package manager running as root included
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
	return end(code, fmt.Sprintf("The install was stopped after %s. The package manager may still be running as root.",
		strs.Span(installTimeout))), nil
}

// Why an install failed, as a user reads it: what sudo or the package manager said last of its error, otherwise the exit code it ended with
func failure(output []string, code int) string {
	for _, line := range slices.Backward(output) {
		text := strings.TrimSpace(line)
		lower := strings.ToLower(text)
		switch {
		case strings.Contains(lower, "incorrect password") || strings.HasPrefix(lower, "sorry, try again"):
			return "The sudo password was wrong."
		case strings.HasPrefix(text, "E: "):
			return "The package manager said: " + strs.Sentence(strings.TrimSpace(text[len("E: "):]))
		case strings.HasPrefix(lower, "error:"):
			return "The package manager said: " + strs.Sentence(strings.TrimSpace(text[len("error:"):]))
		}
	}
	return fmt.Sprintf("The package manager ended with exit code %d.", code)
}

// Exit code of the install, the negated signal number when a signal ended it
func exitOf(cmd *exec.Cmd, err error) int {
	if err == nil {
		return 0
	}
	if _, exited := errors.AsType[*exec.ExitError](err); !exited {
		return 1
	}
	return proc.ExitCode(cmd.ProcessState)
}

// installedRecord is the file in the settings folder that lists the package manager and the system packages a successful agent desktop
// install asked for, one per line with the manager first.
const installedRecord = "bot-desktop-packages.txt"

// keepInstalled records the package manager and the packages a successful install asked for, so an uninstall can list them.
func keepInstalled(cfg *config.Config) {
	manager := Manager()
	if manager == "" {
		return
	}
	lines := append([]string{manager}, Packages[manager]...)
	if err := fsx.Write(filepath.Join(cfg.Dir(), installedRecord), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		log.Warn().Err(err).Msg("The agent desktop's installed packages could not be recorded, so an uninstall does not list them")
	}
}

// InstalledPackages returns the package manager and the system packages a successful agent desktop install asked for. It returns false
// when no install succeeded on this computer or the desktop's programs are missing now.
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
