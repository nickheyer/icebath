package browser

import (
	"errors"
	"os/exec"
)

// platformLaunchers returns macOS's open command.
func platformLaunchers() []Launcher {
	if _, err := exec.LookPath("open"); err != nil {
		return nil
	}
	return []Launcher{{Args: []string{"open", "%s"}}}
}

// systemOpen is unused on macOS because all launchers invoke commands.
func systemOpen(string) error { return errors.ErrUnsupported }
