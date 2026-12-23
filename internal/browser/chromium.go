package browser

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Chromium is the managed package name for bundled Chromium.
const Chromium = "chromium"

// Baked is the container file containing the preinstalled Chromium path.
const Baked = "/etc/icebath/chromium-executable-path"

// systemCommands lists fallback Linux browser commands when no managed package is available.
var systemCommands = []string{"chromium", "chromium-browser"}

// BypassArgs disables Chromium's sandbox in environments where user namespaces are unavailable.
var BypassArgs = []string{"--no-sandbox", "--disable-dev-shm-usage"}

// Pinned returns the configured browser.executable_path with ~ and env vars expanded.
func Pinned(cfg *config.Config) string {
	return os.Expand(fsx.ExpandHome(strings.TrimSpace(cfg.GetString(browserconfig.ExecutablePath))), cfg.Getenv)
}

// ProfileDir returns the configured browser.user_data_dir with ~ expanded.
func ProfileDir(cfg *config.Config) string {
	return fsx.ExpandHome(strings.TrimSpace(cfg.GetString(browserconfig.UserDataDir)))
}

// Managed returns the package-managed Chromium binary path, or empty if not installed.
func (b *Browser) Managed() string {
	installed, err := b.packages.Installed(Chromium, false)
	if err != nil || installed == nil {
		return ""
	}
	return installed.Binary
}

// Unbuilt reports whether the package manager has no Chromium build for this platform.
func (b *Browser) Unbuilt() bool {
	reason, err := b.packages.Missing(Chromium)
	return err == nil && reason != ""
}

// Shipped returns the image-pinned Chromium path and whether an image pin is configured.
func (b *Browser) Shipped() (string, bool) {
	exe, pinned := b.packages.Pinned(Chromium)
	if !pinned || !fsx.IsFile(exe) {
		return "", pinned
	}
	return exe, true
}

// Locate resolves an executable path or searches PATH, returning empty if not found.
func Locate(name string) string {
	name = strings.TrimSpace(name)
	if strings.ContainsRune(name, os.PathSeparator) || runtime.GOOS == "windows" && strings.Contains(name, "/") {
		expanded := fsx.ExpandHome(name)
		if filepath.IsAbs(expanded) && fsx.Executable(expanded) {
			return expanded
		}
		return ""
	}
	found, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return found
}

// system searches systemCommands on PATH for platforms without a managed build.
func system() string {
	for _, name := range systemCommands {
		if found := Locate(name); found != "" {
			return found
		}
	}
	return ""
}

// Executable selects the Chromium binary to run (configured override, image pin, managed package, or system fallback).
func (b *Browser) Executable(cfg *config.Config, override bool) string {
	if override {
		if pinned := Pinned(cfg); pinned != "" {
			return pinned
		}
	}
	if found, shipped := b.Shipped(); shipped {
		return found
	}
	if found := b.Managed(); found != "" {
		return found
	}
	if b.Unbuilt() {
		return system()
	}
	return ""
}

// Resolved returns the executable path on disk for the selected Chromium binary.
func (b *Browser) Resolved(cfg *config.Config) string {
	exe := b.Executable(cfg, true)
	if exe == "" {
		return ""
	}
	if fsx.IsFile(exe) {
		return exe
	}
	return Locate(exe)
}

// MissingHint returns a one-line setup hint when Chromium is missing.
func (b *Browser) MissingHint(cfg *config.Config) string {
	if pinned := Pinned(cfg); pinned != "" {
		return browserconfig.ExecutablePath + " is " + pinned + ", which is not a valid browser executable. Fix it or clear it with " +
			"/settings to use icebath's Chromium."
	}
	if proc.Termux() {
		return "icebath does not include Chromium for Termux. Install Chromium with pkg install x11-repo && pkg install chromium, or set " +
			browserconfig.ExecutablePath + " to an existing browser."
	}
	if lost := b.packages.Lost(Chromium); lost != "" {
		return lost
	}
	if b.Unbuilt() {
		return "icebath does not include Chromium for this computer. Install your distribution's chromium package, or set " +
			browserconfig.ExecutablePath + " to an existing browser."
	}
	return "Chromium is not installed. Install it with /programs install " + Chromium + "."
}

// AppArmor reports whether Ubuntu restricts unprivileged user namespaces.
func AppArmor() bool {
	data, err := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns")
	return err == nil && strings.TrimSpace(string(data)) == "1"
}

// Docker reports whether the process is running inside a Docker container.
func Docker() bool {
	if fsx.Exists("/.dockerenv") {
		return true
	}
	data, err := os.ReadFile("/proc/1/cgroup")
	return err == nil && strings.Contains(string(data), "docker")
}

// Bypass reports whether Chromium requires --no-sandbox on this host: root, a Docker container, Ubuntu's AppArmor user namespace
// restriction, or a kernel that refuses the namespaces Chromium's sandbox needs. Container markers alone cannot answer the last one, since
// a seccomp-filtered runtime without /.dockerenv blocks unshare just as Docker does.
func (b *Browser) Bypass() bool {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		return true
	}
	return Docker() || AppArmor() || b.usernsBlocked()
}

// usernsBlocked reports whether the kernel refuses this user a user namespace, keeping only a standing answer.
func (b *Browser) usernsBlocked() bool {
	b.userns.Lock()
	defer b.userns.Unlock()
	if b.userns.known {
		return b.userns.blocked
	}
	blocked, standing := usernsProbe()
	if !standing {
		return false
	}
	b.userns.known, b.userns.blocked = true, blocked
	if blocked {
		log.Info().Msgf("browser: this host refuses the namespaces Chromium's sandbox needs, so Chromium starts with %s",
			strings.Join(BypassArgs, " "))
	}
	return blocked
}

// Headless reports whether exe is a headless-only build such as headless_shell.
func Headless(exe string) bool {
	return strings.Contains(strings.ToLower(filepath.Base(exe)), "headless") || strings.Contains(exe, "headless_shell")
}

// SameProfile reports whether two paths resolve to the same browser profile directory.
func SameProfile(a, b string) bool {
	return fsx.Written(a) == fsx.Written(b)
}

// NamesProfile reports whether pid's command line specifies profile via --user-data-dir.
func NamesProfile(pid int, profile string) bool {
	for _, word := range terminal.Cmdline(pid) {
		if dir, ok := strings.CutPrefix(word, "--user-data-dir="); ok && SameProfile(dir, profile) {
			return true
		}
	}
	return false
}

// Holder returns the main browser process PID using profile, ignoring --type= helper processes.
func Holder(profile string) (int, bool) {
	for _, pid := range terminal.Pids() {
		argv := terminal.Cmdline(pid)
		if len(argv) == 0 || slices.ContainsFunc(argv, func(word string) bool { return strings.HasPrefix(word, "--type=") }) {
			continue
		}
		if NamesProfile(pid, profile) {
			return pid, true
		}
	}
	return 0, false
}

// RunningOn reports whether a browser process is currently using profile.
func RunningOn(profile string) bool {
	_, ok := Holder(profile)
	return ok
}
