//go:build windows

package theme

import (
	"context"

	"golang.org/x/sys/windows/registry"
)

// Whether the desktop asks programs for light colors, as Windows says it in AppsUseLightTheme of the person's settings; false where it
// says nothing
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
