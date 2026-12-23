//go:build unix && !darwin

package browser

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// desktopBrowsers lists GUI browsers tried directly when no desktop opener is available.
var desktopBrowsers = []string{"firefox", "google-chrome", "chromium", "chromium-browser", "brave-browser", "microsoft-edge"}

// platformLaunchers returns Unix launchers on PATH: Termux, WSL (rundll32 before wslview), and desktop openers/browsers.
func platformLaunchers() []Launcher {
	var out []Launcher
	add := func(args ...string) {
		if _, err := exec.LookPath(args[0]); err == nil {
			out = append(out, Launcher{Args: args})
		}
	}
	if proc.Termux() {
		add("termux-open-url", "%s")
	}
	if insideWSL() {
		add("rundll32.exe", "url.dll,FileProtocolHandler", "%s")
		add("wslview", "%s")
	}
	if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		add("xdg-open", "%s")
		add("gio", "open", "%s")
		add("gvfs-open", "%s")
		add("kde-open", "%s")
		add("kde-open5", "%s")
		add("exo-open", "%s")
		add("x-www-browser", "%s")
		for _, name := range desktopBrowsers {
			add(name, "%s")
		}
	}
	return out
}

// wslKernel reports whether /proc/sys/kernel/osrelease indicates a Microsoft WSL kernel.
var wslKernel = sync.OnceValue(func() bool {
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && strings.Contains(strings.ToLower(string(release)), "microsoft")
})

// insideWSL reports whether the process is running under Windows Subsystem for Linux.
func insideWSL() bool {
	return os.Getenv("WSL_DISTRO_NAME") != "" || os.Getenv("WSL_INTEROP") != "" || wslKernel()
}

// systemOpen is unused on Unix because all launchers invoke commands.
func systemOpen(string) error { return errors.ErrUnsupported }
