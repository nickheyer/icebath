//go:build windows

package theme

import (
	"context"

	"golang.org/x/sys/windows/registry"
)

// SystemLight reports whether Windows is using light mode via the AppsUseLightTheme registry key,
// returning ok=false if the key is missing or unreadable.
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
