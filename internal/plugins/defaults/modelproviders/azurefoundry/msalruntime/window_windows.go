//go:build windows

package msalruntime

import "golang.org/x/sys/windows"

var (
	procGetConsoleWindow = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow")
	procGetAncestor      = windows.NewLazySystemDLL("user32.dll").NewProc("GetAncestor")
)

const gaRootOwner = 3

// ConsoleWindow returns the root owner of the current console window, or 0 if there is no console.
func ConsoleWindow() WindowHandle {
	console, _, _ := procGetConsoleWindow.Call()
	if console == 0 {
		return 0
	}
	root, _, _ := procGetAncestor.Call(console, gaRootOwner)
	return WindowHandle(root)
}

// DesktopWindow returns the desktop window handle as a fallback parent for broker UI.
func DesktopWindow() WindowHandle { return WindowHandle(windows.GetDesktopWindow()) }
