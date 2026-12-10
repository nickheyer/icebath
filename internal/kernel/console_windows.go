//go:build windows

package kernel

import (
	"golang.org/x/sys/windows"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
)

// utf8Page is the Windows console code page for UTF-8.
const utf8Page = 65001

// console switches the Windows console to UTF-8 when configured and returns a function that restores the prior code pages.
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
