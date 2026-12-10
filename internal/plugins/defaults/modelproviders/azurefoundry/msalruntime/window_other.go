//go:build !windows

package msalruntime

// ConsoleWindow returns 0 on non-Windows platforms, where callers supply int64 window handles.
func ConsoleWindow() WindowHandle { return 0 }

// DesktopWindow returns 0 on non-Windows platforms.
func DesktopWindow() WindowHandle { return 0 }
