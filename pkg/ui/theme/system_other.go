//go:build !darwin && !windows

package theme

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// SystemLight reports whether the desktop asks programs for light colors. It asks the freedesktop.org desktop portal for the color scheme
// first, which GNOME, KDE and other desktops answer with 1 for dark or 2 for light. Then it tries the GNOME color-scheme setting, and then
// the GNOME GTK theme name, which means dark when it contains dark and light otherwise. ok is false when none of these sources answers.
func SystemLight(ctx context.Context) (light, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ask := func(name string, args ...string) string {
		out, err := exec.CommandContext(ctx, name, args...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	portal := ask("gdbus", "call", "--session", "--dest", "org.freedesktop.portal.Desktop", "--object-path", "/org/freedesktop/portal/desktop",
		"--method", "org.freedesktop.portal.Settings.Read", "org.freedesktop.appearance", "color-scheme")
	switch {
	case strings.Contains(portal, "uint32 1"):
		return false, true
	case strings.Contains(portal, "uint32 2"):
		return true, true
	}
	switch scheme := ask("gsettings", "get", "org.gnome.desktop.interface", "color-scheme"); {
	case strings.Contains(scheme, "prefer-dark"):
		return false, true
	case strings.Contains(scheme, "prefer-light"):
		return true, true
	}
	if gtk := ask("gsettings", "get", "org.gnome.desktop.interface", "gtk-theme"); gtk != "" {
		return !strings.Contains(strings.ToLower(gtk), "dark"), true
	}
	return false, false
}
