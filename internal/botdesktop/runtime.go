package botdesktop

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	bdconfig "github.com/lotekrelay/icebath/v2/internal/botdesktop/config"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// X11 display number range allocated for local desktops.
const (
	displayMin = 20
	displayMax = 89
)

// Startup wait timeouts for local and sandbox launchers.
const (
	DefaultWait = 15 * time.Second
	sandboxWait = 20 * time.Second
)

// Thresholds for treating an idle human lease as abandoned.
const (
	abandonedWindows = 4
	abandonedMin     = 10 * time.Minute
)

// Required lists binaries needed on PATH for a local desktop.
var Required = []string{"Xvnc", "xfwm4", "xfce4-panel", "xfdesktop", "xfsettingsd", "dbus-run-session", "xauth", "xdpyinfo", "setxkbmap", "xprop"}

// Packages maps supported package managers to desktop dependencies.
var Packages = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		"apt": {"tigervnc-standalone-server", "xfce4-panel", "xfwm4", "xfdesktop4", "xfce4-settings", "xfce4-terminal", "dbus-x11", "x11-xserver-utils",
			"x11-utils", "x11-xkb-utils", "xauth", "fonts-dejavu-core"},
		"dnf": {"tigervnc-x11-server", "xfce4-panel", "xfwm4", "xfdesktop", "xfce4-settings", "xfce4-terminal", "dbus-daemon", "xsetroot", "xset",
			"xdpyinfo", "xprop", "xorg-x11-xauth", "setxkbmap", "dejavu-sans-fonts"},
		"pacman": {"tigervnc", "xfce4-panel", "xfwm4", "xfdesktop", "xfce4-settings", "xfce4-terminal", "dbus", "xorg-xsetroot", "xorg-xset",
			"xorg-xdpyinfo", "xorg-xprop", "xorg-xauth", "xorg-setxkbmap", "ttf-dejavu"},
	}
})

// StateDir returns the profile's desktop state directory.
func StateDir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "bot-desktop")
}

// LauncherLog is the launcher output filename inside StateDir.
const LauncherLog = "launcher.log"

// Supported reports whether local desktops are supported on this OS (Linux only).
func Supported() bool { return runtime.GOOS == "linux" }

func which(name string) string {
	found, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return found
}

// Missing returns Required binaries not found on PATH.
func Missing() []string {
	var out []string
	for _, b := range Required {
		if which(b) == "" {
			out = append(out, b)
		}
	}
	return out
}

// Manager returns the host's package manager (apt, dnf, or pacman), or empty if none.
func Manager() string {
	for _, m := range []string{"apt-get", "dnf", "pacman"} {
		if which(m) != "" {
			return strings.TrimSuffix(m, "-get")
		}
	}
	return ""
}

// InstallCommand returns the shell command to install desktop packages, or empty if unavailable.
func InstallCommand() string {
	m := Manager()
	if m == "" {
		return ""
	}
	pkgs := strings.Join(Packages()[m], " ")
	body := map[string]string{
		"apt":    "apt-get install -y --no-install-recommends " + pkgs,
		"dnf":    "dnf install -y " + pkgs,
		"pacman": "pacman -S --needed --noconfirm " + pkgs,
	}[m]
	if root() {
		return body
	}
	return "sudo " + body
}

// Installable reports whether desktop packages can be installed on this host.
func Installable() bool {
	return Manager() != "" && (root() || which("sudo") != "")
}

// Status describes the current state of a profile's desktop.
type Status struct {
	Profile   string
	Supported bool
	Installed bool
	Missing   []string
	Running   bool
	// Launcher PID, or 0 if not running.
	PID      int
	Display  string
	Socket   string
	Geometry string
	// Command to install missing dependencies.
	Install string
	// Chromium binary resolved for the desktop.
	Browser string
	// Startup blocker reason, if any.
	Blocker string
	// Available and limit memory in MB (-1 if unknown).
	Available, Limit int
	// Placement target: "gateway", "terminal:<backend>" or "refused:<backend>".
	Placement string
	// Title of the sandbox the desktop runs in. With Nowhere set, the title of the sandbox without desktop support
	Sandbox string
	// The desktop runs in the agent's command sandbox, not on this computer
	Sandboxed bool
	// The settings let the desktop run nowhere: the agent's command sandbox has no desktop support and bot_desktop.placement keeps the
	// desktop off this computer. Blocker says why
	Nowhere bool
	// Pending sandbox image switch prompt, if any.
	Switch *terminal.Switch
	Lease  Lease
}

// launcher identifies a launcher process by PID and start time.
type launcher struct {
	pid  int
	born int64
}

// recorded reads the PID and start time from launcher.pid.
func recorded(cfg *config.Config) (launcher, bool) {
	raw, _ := trimmed(filepath.Join(StateDir(cfg), "launcher.pid"))
	pidText, bornText, _ := strings.Cut(raw, " ")
	pid, err1 := strconv.Atoi(pidText)
	born, err2 := strconv.ParseInt(strings.TrimSpace(bornText), 10, 64)
	if err1 != nil || err2 != nil || pid <= 0 {
		return launcher{}, false
	}
	return launcher{pid, born}, true
}

// live verifies that the recorded launcher process is still running.
func live(cfg *config.Config) (launcher, bool) {
	l, ok := recorded(cfg)
	if !ok || !terminal.Alive(l.pid) {
		return launcher{}, false
	}
	if born, ok := terminal.StartTime(l.pid); !ok || born != l.born {
		return launcher{}, false
	}
	return l, true
}

// xLock reads the PID from an X11 display lock file.
func xLock(num int) (int, bool) {
	raw, ok := trimmed(fmt.Sprintf("/tmp/.X%d-lock", num))
	if !ok {
		return 0, false
	}
	pid, err := strconv.Atoi(raw)
	return pid, err == nil
}

// xBound reports whether the abstract X11 Unix socket for num is bound.
func xBound(num int) bool {
	raw, ok := trimmed("/proc/net/unix")
	if !ok {
		return false
	}
	want := fmt.Sprintf("/tmp/.X11-unix/X%d", num)
	for _, line := range strings.Split(raw, "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.TrimLeft(f[len(f)-1], "@") == want {
			return true
		}
	}
	return false
}

// displayTaken reports whether an active X server owns display num.
func displayTaken(num int) bool {
	pid, ok := xLock(num)
	return ok && terminal.Alive(pid) || xBound(num)
}

// reapOrphan stops a leftover Xvnc server from a dead launcher and cleans up state files.
func reapOrphan(cfg *config.Config, dir string) bool {
	sock := filepath.Join(dir, "rfb.sock")
	ours := func(argv []string) bool {
		return len(argv) > 0 && strings.Contains(filepath.Base(argv[0]), "Xvnc") && slices.Contains(argv, sock)
	}
	display, _ := trimmed(filepath.Join(dir, "display"))
	pid, found := 0, false
	if num, err := strconv.Atoi(display); err == nil {
		pid, found = xLock(num)
	}
	if !found || !terminal.Alive(pid) {
		found = false
		for _, p := range terminal.Pids() {
			if ours(terminal.Cmdline(p)) {
				pid, found = p, true
				break
			}
		}
		if !found {
			return false
		}
	}
	dead, haveDead := recorded(cfg)
	group, err := pgid(pid)
	if err != nil {
		return false
	}
	ownGroup := haveDead && group == dead.pid
	if !ownGroup && !ours(terminal.Cmdline(pid)) {
		return false
	}
	log.Warn().Msgf("Agent desktop launcher exited, but X server (pid %d) is still running on :%s, so icebath stops it", pid,
		cmp.Or(display, "?"))
	if !ownGroup {
		group = 0
	}
	stopGroup(group, pid, 2*time.Second)
	if display != "" {
		os.Remove(fmt.Sprintf("/tmp/.X%s-lock", display))
	}
	for _, name := range []string{"launcher.pid", "env", "rfb.sock"} {
		os.Remove(filepath.Join(dir, name))
	}
	return true
}

// stopGroup sends SIGTERM, then SIGKILL after grace, to the process group or PID.
func stopGroup(group, pid int, grace time.Duration) {
	gone := func() bool {
		if group == 0 {
			return !terminal.Alive(pid)
		}
		return terminal.GroupGone(group)
	}
	send := func(force bool) {
		if group > 0 {
			terminal.SignalGroup(group, force)
			return
		}
		if p, err := os.FindProcess(pid); err == nil {
			if force {
				p.Kill()
			} else {
				p.Signal(sigterm)
			}
		}
	}
	send(false)
	for deadline := time.Now().Add(grace); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if gone() {
			return
		}
	}
	send(true)
	for deadline := time.Now().Add(time.Second); !gone() && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
}

// allocLock returns the lock file path used when allocating a local display number.
func allocLock() string {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "icebath-bot-desktop-alloc.lock")
}

// Shared returns host-level desktop state files shared across profiles.
func Shared() []string {
	return []string{allocLock()}
}

// pickDisplay returns the profile's previous display if free, or the next available display in range.
func pickDisplay(cfg *config.Config) (int, error) {
	raw, _ := trimmed(filepath.Join(StateDir(cfg), "display"))
	if num, err := strconv.Atoi(raw); err == nil && !displayTaken(num) {
		return num, nil
	}
	for num := displayMin; num <= displayMax; num++ {
		if !displayTaken(num) {
			return num, nil
		}
	}
	return 0, errors.New("No free display numbers available for the agent desktop. Stop another desktop or X server and try again.")
}

// Env returns a clone of base merged with the running desktop's DISPLAY, XAUTHORITY, and D-Bus variables (with WAYLAND_DISPLAY removed).
func (d *Desktop) Env(ctx context.Context, cfg *config.Config, base map[string]string) map[string]string {
	out := maps.Clone(base)
	if out == nil {
		out = map[string]string{}
	}
	published, err := d.Published(ctx, cfg)
	if err != nil {
		log.Debug().Err(err).Msg("Agent desktop: published variables unreadable")
	}
	if len(published) > 0 {
		d.Touch(cfg)
		maps.Copy(out, published)
		delete(out, "WAYLAND_DISPLAY")
	}
	return out
}

// Ready ensures the desktop is started if running in a sandbox or if auto-start is enabled.
func (d *Desktop) Ready(ctx context.Context, cfg *config.Config) {
	if published, _ := d.Published(ctx, cfg); published["DISPLAY"] != "" {
		d.Touch(cfg)
		return
	}
	switch d.Resolve(cfg).Where {
	case Refused:
		return
	case Terminal:
		if _, err := d.Start(ctx, cfg, DefaultWait); err != nil {
			log.Info().Msg("Agent desktop sandbox start deferred to tool: " + err.Error())
		}
		return
	}
	if !d.autoStart(cfg) {
		return
	}
	if _, err := d.Start(ctx, cfg, DefaultWait); err != nil {
		log.Info().Msg("Agent desktop auto-start skipped: " + err.Error())
	}
}

// Place returns the desktop placement target, starting a sandbox desktop first if needed.
func (d *Desktop) Place(ctx context.Context, cfg *config.Config) (string, error) {
	where := d.Resolve(cfg)
	switch where.Where {
	case Refused:
		return "", errors.New(where.Reason)
	case Gateway:
		return Gateway, nil
	}
	running, err := d.sandboxRunning(ctx, cfg)
	if err != nil {
		return "", err
	}
	published := map[string]string{}
	if running {
		if published, err = d.Published(ctx, cfg); err != nil {
			return "", err
		}
	}
	if !running || published["DISPLAY"] == "" {
		if _, err := d.Start(ctx, cfg, DefaultWait); err != nil {
			return "", err
		}
	}
	return Terminal, nil
}

// autoStart reports whether local headless auto-start is enabled and prerequisites are met.
func (d *Desktop) autoStart(cfg *config.Config) bool {
	if !Supported() || os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" || len(Missing()) > 0 {
		return false
	}
	return cfg.GetBool(bdconfig.AutoStart)
}

// Touch updates the desktop activity timestamp and starts watching the profile.
func (d *Desktop) Touch(cfg *config.Config) {
	d.watch(cfg)
	path := filepath.Join(StateDir(cfg), "activity")
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600); err == nil {
		f.Close()
		now := time.Now()
		os.Chtimes(path, now, now)
	}
}

// lastUse returns the latest activity or publish timestamp for cfg.
func lastUse(cfg *config.Config) (time.Time, bool) {
	for _, name := range []string{"activity", "env"} {
		if st, err := os.Stat(filepath.Join(StateDir(cfg), name)); err == nil {
			return st.ModTime(), true
		}
	}
	return time.Time{}, false
}

// idle returns the duration since the desktop was last used.
func idle(cfg *config.Config) (time.Duration, bool) {
	used, known := lastUse(cfg)
	if !known {
		return 0, false
	}
	return max(0, time.Since(used)), true
}

// idleDue reports how long the desktop has been idle if it is eligible for an idle stop.
func (d *Desktop) idleDue(ctx context.Context, cfg *config.Config) (time.Duration, bool) {
	limit := cfg.GetDuration(bdconfig.IdleStop)
	running, err := d.Running(ctx, cfg)
	if limit <= 0 || err != nil || !running {
		return 0, false
	}
	unused, known := idle(cfg)
	if !known || unused < limit {
		return 0, false
	}
	if d.HumanHolds(cfg) && unused < max(limit*abandonedWindows, abandonedMin) {
		return 0, false
	}
	return unused, true
}

// StopIfIdle stops the desktop if idle past its timeout and releases any abandoned human lease.
func (d *Desktop) StopIfIdle(ctx context.Context, cfg *config.Config) (bool, error) {
	unused, due := d.idleDue(ctx, cfg)
	if !due {
		return false, nil
	}
	var held Lease
	still := func() bool {
		held = d.Lease(cfg)
		_, due := d.idleDue(ctx, cfg)
		return due
	}
	log.Info().Msgf("Agent desktop for profile %s idle for %.0f min; stopping", cfg.Profile(), unused.Minutes())
	stopped, err := d.Stop(ctx, cfg, still)
	if err != nil || !stopped {
		return false, err
	}
	if held.Holder == Human {
		epoch := held.Epoch
		if _, err := d.Release(cfg, Handback{Viewer: held.Viewer, Epoch: &epoch}); err != nil {
			log.Warn().Msgf("Agent desktop for profile %s stopped, but its abandoned lease was not released: %s", cfg.Profile(), err)
		}
	}
	return true, nil
}

// Published returns the environment variables published by the running desktop.
func (d *Desktop) Published(ctx context.Context, cfg *config.Config) (map[string]string, error) {
	if m := readMarker(cfg); m != nil {
		published := map[string]string{}
		err := d.sandbox(ctx, cfg, false, func(env terminal.Environment) error {
			if env == nil {
				return nil
			}
			dir, err := d.remoteDir(env, cfg)
			if err != nil {
				return err
			}
			published, err = d.sandboxPublished(cfg, env, dir)
			return err
		})
		return published, err
	}
	_, alive := live(cfg)
	return localPublished(cfg, alive), nil
}

// localPublished reads the published env file while the local launcher is alive.
func localPublished(cfg *config.Config, alive bool) map[string]string {
	if !alive {
		return map[string]string{}
	}
	raw, ok := trimmed(filepath.Join(StateDir(cfg), "env"))
	if !ok || raw == "" {
		return map[string]string{}
	}
	return parseEnv(raw)
}

// Socket returns the local VNC socket path, or empty if stopped or sandboxed.
func Socket(cfg *config.Config) string {
	if readMarker(cfg) != nil {
		return ""
	}
	_, alive := live(cfg)
	return localSocket(cfg, alive)
}

// localSocket returns the local VNC socket path if the launcher is alive.
func localSocket(cfg *config.Config, alive bool) string {
	if !alive {
		return ""
	}
	sock := filepath.Join(StateDir(cfg), "rfb.sock")
	if !fsx.Exists(sock) {
		return ""
	}
	return sock
}

// sandboxRunning checks whether a sandbox desktop marker still has a live sandbox.
func (d *Desktop) sandboxRunning(ctx context.Context, cfg *config.Config) (bool, error) {
	m := readMarker(cfg)
	if m == nil {
		return false, nil
	}
	kept := false
	if err := d.sandbox(ctx, cfg, false, func(env terminal.Environment) error { kept = env != nil; return nil }); err != nil {
		return false, err
	}
	if kept || d.markerAlive(cfg, m) {
		return true, nil
	}
	return false, dropMarker(cfg)
}

// owned runs work against the marked sandbox environment, reconnecting if alive.
func (d *Desktop) owned(ctx context.Context, cfg *config.Config, work func(env terminal.Environment) error) error {
	m := readMarker(cfg)
	if m == nil {
		return work(nil)
	}
	return d.sandbox(ctx, cfg, d.markerAlive(cfg, m), work)
}

// Running reports whether the desktop has published a DISPLAY.
func (d *Desktop) Running(ctx context.Context, cfg *config.Config) (bool, error) {
	published, err := d.Published(ctx, cfg)
	return published["DISPLAY"] != "", err
}

// geometry returns the screen size setting.
func geometry(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(bdconfig.Geometry))
}

// Status returns the current desktop status for cfg.
func (d *Desktop) Status(ctx context.Context, cfg *config.Config) (Status, error) {
	where := d.Resolve(cfg)
	if where.Where == Terminal || readMarker(cfg) != nil {
		return d.sandboxStatus(ctx, cfg, where)
	}
	supported := Supported()
	missing := slices.Clone(Required)
	if supported {
		missing = Missing()
	}
	l, alive := live(cfg)
	published := localPublished(cfg, alive)
	running := alive && published["DISPLAY"] != ""
	mem := Memory{Available: -1, Limit: -1}
	if supported {
		mem = memory()
	}
	st := Status{Profile: cfg.Profile(), Supported: supported, Installed: len(missing) == 0, Missing: missing, Running: running,
		Display: published["DISPLAY"], Socket: localSocket(cfg, alive), Geometry: geometry(cfg), Available: mem.Available, Limit: mem.Limit,
		Placement: Gateway, Lease: d.Lease(cfg)}
	if alive {
		st.PID = l.pid
	}
	if len(missing) > 0 {
		st.Install = InstallCommand()
	}
	if supported {
		st.Browser = d.Executable(cfg)
	}
	if !running && len(missing) == 0 && supported {
		st.Blocker = blocker(mem, minFree(cfg))
	}
	if where.Where == Refused && !alive {
		// No launcher runs here, and the settings keep the desktop off this computer, so it runs nowhere until they change.
		st.Nowhere, st.Placement, st.Sandbox, st.Blocker = true, Refused+":"+where.Backend, d.title(cfg, where.Backend), where.Reason
	}
	return st, nil
}

// title returns the title of the terminal backend named name, or name when no backend has that name.
func (d *Desktop) title(cfg *config.Config, name string) string {
	if backend, ok := d.terminal.Named(cfg, name); ok && backend.Title != "" {
		return backend.Title
	}
	return name
}

// sandboxStatus returns the status of a desktop placed in a sandbox.
func (d *Desktop) sandboxStatus(ctx context.Context, cfg *config.Config, where Placement) (Status, error) {
	missing, published := []string{}, map[string]string{}
	err := d.owned(ctx, cfg, func(env terminal.Environment) error {
		if env == nil {
			return nil
		}
		dir, err := d.remoteDir(env, cfg)
		if err != nil {
			return err
		}
		missing, published, err = d.sandboxSurvey(cfg, env, dir)
		return err
	})
	if err != nil {
		return Status{}, err
	}
	// A sandbox desktop left running while the agent's commands moved back to this computer still reads as on this computer.
	st := Status{Profile: cfg.Profile(), Supported: true, Installed: true, Missing: missing, Running: published["DISPLAY"] != "",
		Display: published["DISPLAY"], Geometry: geometry(cfg), Available: -1, Limit: -1, Placement: Terminal + ":" + where.Backend,
		Sandbox: d.title(cfg, where.Backend), Sandboxed: where.Backend != "local", Lease: d.Lease(cfg)}
	if len(missing) > 0 {
		st.Blocker = fmt.Sprintf("The command sandbox is missing %s. %s Or set %s to %s to run the desktop on the server's computer.",
			strings.Join(missing, ", "), d.imageAdvice(cfg, where.Backend), bdconfig.Placement, bdconfig.Gateway)
		if backend, ok := d.terminal.Named(cfg, where.Backend); ok && backend.Switch != nil {
			if sw := backend.Switch(cfg); sw != nil {
				st.Switch = sw
				st.Blocker = fmt.Sprintf("Your sandbox still uses %s, which has no desktop. Move it to %s with /desktop switch, or keep it with "+
					"/desktop keep. Files in /root and /workspace are preserved, and installed packages reinstall when needed.", sw.Current, sw.Target)
			}
		}
	}
	return st, nil
}

// Start launches the desktop for cfg if not already running and waits for it to publish.
func (d *Desktop) Start(ctx context.Context, cfg *config.Config, wait time.Duration) (Status, error) {
	d.watch(cfg)
	where := d.Resolve(cfg)
	switch {
	case where.Where == Refused:
		return Status{}, errors.New(where.Reason)
	case where.Where == Terminal:
		return d.startInSandbox(ctx, cfg, wait)
	case !Supported():
		return Status{}, errors.New("The agent desktop is only supported on Linux.")
	}
	if missing := Missing(); len(missing) > 0 {
		need := "The agent desktop requires " + strings.Join(missing, ", ") + " on this computer"
		switch {
		case Manager() == "":
			return Status{}, errors.New(need + ", and apt, dnf, and pacman are unavailable, so icebath cannot install them. " +
				"Install TigerVNC (Xvnc) and the Xfce core using your distribution's package manager.")
		case !Installable():
			return Status{}, errors.New(need + ", and icebath cannot install them without root or sudo. In a " +
				"Docker image, install these packages during the image build.")
		}
		return Status{}, errors.New(need + ". Install them with: " + InstallCommand())
	}
	dir := StateDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Status{}, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return Status{}, err
	}
	unlock, err := fsx.Lock(ctx, filepath.Join(dir, "start.lock"), -1)
	if err != nil {
		return Status{}, err
	}
	defer unlock()
	if l, ok := live(cfg); ok {
		if published, err := d.Published(ctx, cfg); err != nil {
			return Status{}, err
		} else if published["DISPLAY"] != "" {
			return d.Status(ctx, cfg)
		}
		// The launcher is still starting, like one an icebath left behind when it ended while it waited. A second launcher would take
		// over the files the first one uses, so the start waits for the first one.
		if st, settled, err := d.await(ctx, cfg, dir, l, wait); settled {
			return st, err
		}
	}
	floor := minFree(cfg)
	mem := memory()
	if reason := blocker(mem, floor); reason != "" {
		return Status{}, errors.New(reason)
	}
	if mem.Available >= 0 && mem.Available < tight(floor) {
		log.Warn().Msgf("Agent desktop starting with %d MB available. Opening browser tabs may consume most of it.", mem.Available)
	}
	if _, ok := live(cfg); !ok {
		reapOrphan(cfg, dir)
	}
	if err := os.MkdirAll(filepath.Dir(allocLock()), 0o700); err != nil {
		return Status{}, err
	}
	st, err := d.spawn(ctx, cfg, dir, wait)
	if _, failed := errors.AsType[*launchError](err); failed {
		os.Remove(filepath.Join(dir, "display"))
	}
	return st, err
}

// launchError marks a startup failure so the claimed display file is cleaned up.
type launchError struct{ message string }

func (e *launchError) Error() string { return e.message }

// await waits up to wait for the launcher l, alive but not published yet, to publish, as spawn waits for a launcher it starts. It reports
// false when the launcher ends first, leaving the start to a new launcher, respects ctx cancellation without killing the live launcher,
// and stops the launcher and reports the failure once wait passes.
func (d *Desktop) await(ctx context.Context, cfg *config.Config, dir string, l launcher, wait time.Duration) (Status, bool, error) {
	deadline := time.Now().Add(wait)
	for {
		if _, ok := live(cfg); !ok {
			return Status{}, false, nil
		}
		_, envErr := os.Stat(filepath.Join(dir, "env"))
		_, sockErr := os.Stat(filepath.Join(dir, "rfb.sock"))
		if envErr == nil && sockErr == nil {
			log.Info().Msgf("Agent desktop for profile %s finished starting", cfg.Profile())
			d.Touch(cfg)
			st, err := d.Status(ctx, cfg)
			return st, true, err
		}
		if !time.Now().Before(deadline) {
			break
		}
		timer := time.NewTimer(min(100*time.Millisecond, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return Status{}, true, ctx.Err()
		case <-timer.C:
		}
	}
	stopGroup(l.pid, l.pid, 2*time.Second)
	for _, name := range []string{"launcher.pid", "env", "rfb.sock", "display"} {
		os.Remove(filepath.Join(dir, name))
	}
	return Status{}, true, &launchError{fmt.Sprintf("The agent desktop did not start within %s. Check %s for details.",
		strs.Span(wait.Round(time.Second)), filepath.Join(dir, LauncherLog))}
}

// spawn starts the local launcher under the display allocation lock and waits for it to publish.
func (d *Desktop) spawn(ctx context.Context, cfg *config.Config, dir string, wait time.Duration) (Status, error) {
	unlockAlloc, err := fsx.Lock(ctx, allocLock(), -1)
	if err != nil {
		return Status{}, err
	}
	released := false
	release := func() {
		if !released {
			released = true
			unlockAlloc()
		}
	}
	defer release()
	num, err := pickDisplay(cfg)
	if err != nil {
		return Status{}, &launchError{err.Error()}
	}
	if err := fsx.Write(filepath.Join(dir, "display"), []byte(strconv.Itoa(num)), 0o600); err != nil {
		return Status{}, err
	}
	envFile := filepath.Join(dir, "env")
	os.Remove(envFile)
	if err := fsx.Write(filepath.Join(dir, idleFile), []byte(d.rule(cfg)), 0o600); err != nil {
		return Status{}, err
	}
	env := d.terminal.ChildEnv(cfg, nil)
	if real := env["ICEBATH_REAL_HOME"]; real != "" {
		env["HOME"] = real
	}
	for _, k := range []string{"DISPLAY", "XAUTHORITY", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS", "SESSION_MANAGER"} {
		delete(env, k)
	}
	maps.Copy(env, map[string]string{
		"ICEBATH_BD_PROFILE":     cfg.Profile(),
		"ICEBATH_BD_DISPLAY_NUM": strconv.Itoa(num),
		"ICEBATH_BD_SOCKET":      filepath.Join(dir, "rfb.sock"),
		"ICEBATH_BD_XAUTH":       filepath.Join(dir, "Xauthority"),
		"ICEBATH_BD_ENV_FILE":    envFile,
		"ICEBATH_BD_CONFIG_HOME": filepath.Join(dir, "xdg"),
		"ICEBATH_BD_GEOMETRY":    geometry(cfg),
	})
	if exe, profile, ok := d.dock(cfg); ok {
		if err := seed(profile); err != nil {
			return Status{}, fmt.Errorf("Failed to write quiet browser preferences to %s: %w", profile, err)
		}
		env["ICEBATH_BD_BROWSER_EXEC"], env["ICEBATH_BD_BROWSER_EXEC_LINE"] = exe, execLine(exe, profile, d.browser.Bypass())
	}
	// Capture launcher output in a rotated log file.
	logPath := filepath.Join(dir, LauncherLog)
	logFile, err := logs.Capture(cfg, logPath)
	if err != nil {
		return Status{}, err
	}
	// Both files are replaced in one step, never rewritten in place: bash reads a script from its file while running it, and the desktop
	// reads the wallpaper whenever it draws it.
	script := filepath.Join(dir, "launcher.sh")
	if err := fsx.Publish(script, launcherScript, 0o700); err != nil {
		logFile.Close()
		return Status{}, err
	}
	if err := fsx.Publish(filepath.Join(dir, "wallpaper.png"), wallpaperPNG, 0o600); err != nil {
		logFile.Close()
		return Status{}, err
	}
	cmd := exec.Command(cmp.Or(packages.Which("bash", env["PATH"]), "bash"), script)
	cmd.Env = proc.Environ(env)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = sessionAttr()
	err = cmd.Start()
	logFile.Close()
	if err != nil {
		return Status{}, err
	}
	pid := cmd.Process.Pid
	child := d.reap(cmd.Process)
	born, _ := terminal.StartTime(pid)
	if err := fsx.Write(filepath.Join(dir, "launcher.pid"), fmt.Appendf(nil, "%d %d", pid, born), 0o600); err != nil {
		return Status{}, err
	}
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if _, ok := xLock(num); ok {
			release()
		}
		select {
		case <-child.exited:
			data, _ := os.ReadFile(logPath)
			return Status{}, &launchError{fmt.Sprintf("The agent desktop exited during startup with code %d:\n%s", child.code, strings.TrimSpace(text(data)))}
		default:
		}
		_, envErr := os.Stat(envFile)
		_, sockErr := os.Stat(filepath.Join(dir, "rfb.sock"))
		if envErr == nil && sockErr == nil {
			log.Info().Msgf("Agent desktop for profile %s started on :%d", cfg.Profile(), num)
			d.Touch(cfg)
			return d.Status(ctx, cfg)
		}
	}
	stopGroup(pid, pid, 2*time.Second)
	// A closing desktop reaps nothing more, so the stopped launcher is left to the system.
	select {
	case <-child.exited:
	case <-d.life.Done():
	}
	for _, name := range []string{"launcher.pid", "env", "rfb.sock"} {
		os.Remove(filepath.Join(dir, name))
	}
	return Status{}, &launchError{fmt.Sprintf("The agent desktop did not start within %s. Check %s for details.", strs.Span(wait.Round(time.Second)), logPath)}
}

// startInSandbox launches the desktop inside the terminal sandbox and records its env locally.
func (d *Desktop) startInSandbox(ctx context.Context, cfg *config.Config, wait time.Duration) (Status, error) {
	dir := StateDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Status{}, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return Status{}, err
	}
	var published map[string]string
	err := d.sandbox(ctx, cfg, true, func(env terminal.Environment) error {
		if env == nil {
			return errNoSandbox
		}
		unlock, err := fsx.Lock(ctx, filepath.Join(dir, "start.lock"), -1)
		if err != nil {
			return err
		}
		defer unlock()
		exe, err := d.SandboxChromium(env)
		if err != nil {
			return err
		}
		line := ""
		if exe != "" {
			profile, err := d.SandboxProfile(cfg, env)
			if err != nil {
				return err
			}
			if err := d.SeedSandboxProfile(env, profile); err != nil {
				return fmt.Errorf("Failed to write quiet browser preferences in sandbox to %s: %w", profile, err)
			}
			line = execLine(exe, profile, true)
		}
		published, err = d.sandboxStart(cfg, env, geometry(cfg), max(wait, sandboxWait), exe, line)
		return err
	})
	if err != nil {
		return Status{}, err
	}
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(published)) {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(published[k])
		b.WriteByte('\n')
	}
	if err := fsx.Write(filepath.Join(dir, "env"), []byte(b.String()), 0o600); err != nil {
		return Status{}, err
	}
	d.Touch(cfg)
	return d.Status(ctx, cfg)
}

// Stop stops the desktop if still returns true, returning whether a running process was signaled.
func (d *Desktop) Stop(ctx context.Context, cfg *config.Config, still func() bool) (bool, error) {
	if readMarker(cfg) != nil || d.Resolve(cfg).Where == Terminal {
		if still != nil && !still() {
			return false, nil
		}
		stopped := false
		err := d.owned(ctx, cfg, func(env terminal.Environment) error {
			if env == nil {
				return nil
			}
			var err error
			stopped, err = d.sandboxStop(cfg, env)
			return err
		})
		if err != nil {
			return false, err
		}
		if err := dropMarker(cfg); err != nil {
			return false, err
		}
		for _, name := range []string{"env", "activity"} {
			if err := os.Remove(filepath.Join(StateDir(cfg), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
		}
		return stopped, nil
	}
	if !Supported() {
		return false, nil
	}
	dir := StateDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	unlock, err := fsx.Lock(ctx, filepath.Join(dir, "start.lock"), -1)
	if err != nil {
		return false, err
	}
	defer unlock()
	if still != nil && !still() {
		log.Info().Msgf("Agent desktop for profile %s changed while the idle stop waited, so it keeps running", cfg.Profile())
		return false, nil
	}
	return stopLocked(cfg, dir), nil
}

// seed writes quiet browser preferences unless a browser is already running on the profile.
func seed(profile string) error {
	if browser.RunningOn(profile) {
		return nil
	}
	return browser.Seed(profile, true)
}

// stopLocked stops the local launcher or reaps an orphaned X server under start.lock.
func stopLocked(cfg *config.Config, dir string) bool {
	l, ok := live(cfg)
	if !ok {
		reaped := reapOrphan(cfg, dir)
		os.Remove(filepath.Join(dir, "env"))
		return reaped
	}
	stopGroup(l.pid, l.pid, 5*time.Second)
	for _, name := range []string{"launcher.pid", "env", "activity", idleFile} {
		os.Remove(filepath.Join(dir, name))
	}
	return true
}

// SwitchImage switches the sandbox to an image with desktop support, or keeps the current image.
func (d *Desktop) SwitchImage(ctx context.Context, cfg *config.Config, approve bool) (string, error) {
	where := d.Resolve(cfg)
	backend, ok := d.terminal.Named(cfg, where.Backend)
	if !ok || backend.Switch == nil || backend.Decide == nil {
		return "", errors.New("No sandbox image switch is pending for this profile.")
	}
	sw := backend.Switch(cfg)
	if sw == nil {
		return "", errors.New("No sandbox image switch is pending for this profile.")
	}
	image, err := backend.Decide(cfg, sw, approve)
	if err != nil {
		return "", err
	}
	if approve {
		d.terminal.Evict(cfg, "", "")
	}
	return image, nil
}

// Command builds a host command and environment to run argv inside the sandbox desktop.
func (d *Desktop) Command(ctx context.Context, cfg *config.Config, argv []string, vars map[string]string, what string, start bool) ([]string,
	map[string]string, error) {
	if start {
		where, err := d.Place(ctx, cfg)
		if err != nil || where == Gateway {
			return nil, nil, err
		}
	} else if !d.InSandbox(cfg) {
		return nil, nil, nil
	}
	published, err := d.Published(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	if published["DISPLAY"] == "" {
		if !start {
			return nil, nil, nil
		}
		return nil, nil, errors.New("The sandbox agent desktop is not running. Start it again.")
	}
	merged := maps.Clone(published)
	maps.Copy(merged, vars)
	var command []string
	var local map[string]string
	err = d.sandbox(ctx, cfg, start, func(env terminal.Environment) error {
		if env == nil {
			if start {
				return errors.New("The command sandbox is not running, so " + argv[0] + " cannot run.")
			}
			return nil
		}
		var err error
		command, local, err = d.DisplayCommand(env, merged, argv, what)
		return err
	})
	if err == nil && command != nil {
		d.Touch(cfg)
	}
	return command, local, err
}
