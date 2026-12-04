//go:build !darwin && !windows

package theme

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// Whether the desktop asks programs for light colors: the color scheme the desktop portal of freedesktop.org says, as GNOME, KDE and the
// others answer it (1 dark, 2 light, 0 no preference), otherwise GNOME's own color-scheme, otherwise whether the name of its GTK theme says
// dark; false where none of them says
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
