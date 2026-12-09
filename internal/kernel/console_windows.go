//go:build windows

package kernel

import (
	"golang.org/x/sys/windows"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
)

// Code page for UTF-8 on Windows
const utf8Page = 65001

// Switches the Windows console to UTF-8 text while the Windows UTF-8 setting is on, for a server, a command and a window alike. The
// returned function restores the code pages the console had. A process with no console changes nothing
func (p *Program) console() func() {
	if !p.Config.GetBool(appconfig.UTF8) {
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
