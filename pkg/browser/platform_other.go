//go:build !unix && !windows

package browser

import "errors"

// platformLaunchers returns nil on unsupported platforms; only BROWSER entries are used.
func platformLaunchers() []Launcher { return nil }

// systemOpen is unsupported on this platform.
func systemOpen(string) error { return errors.ErrUnsupported }
