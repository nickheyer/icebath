//go:build windows

package theme

import (
	"context"

	"golang.org/x/sys/windows/registry"
)

// SystemLight reports whether the desktop asks programs for light colors, from the AppsUseLightTheme value in the current user's Windows
// personalization settings. ok is false when that value is missing or cannot be read.
func SystemLight(context.Context) (light, ok bool) {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false, false
	}
	defer key.Close()
	value, _, err := key.GetIntegerValue("AppsUseLightTheme")
	if err != nil {
		return false, false
	}
	return value != 0, true
}
