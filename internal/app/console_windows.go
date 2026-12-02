//go:build windows

package app

import (
	"golang.org/x/sys/windows"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
)

// Code page of UTF-8 on Windows
const utf8Page = 65001

// Switches the console of Windows to UTF-8 text while Windows UTF-8 says so, the code pages it had put back by what it returns; nothing
// for a process with no console
func (a *App) Console() func() {
	if !a.config.GetBool(appconfig.UTF8) {
		return func() {}
	}
	input, inErr := windows.GetConsoleCP()
	output, outErr := windows.GetConsoleOutputCP()
	if inErr != nil || outErr != nil {
		return func() {}
	}
	windows.SetConsoleCP(utf8Page)
	windows.SetConsoleOutputCP(utf8Page)
	return func() {
		windows.SetConsoleCP(input)
		windows.SetConsoleOutputCP(output)
	}
}
