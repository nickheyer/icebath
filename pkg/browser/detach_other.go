//go:build !unix && !windows

package browser

import "syscall"

// Detaching is a no-op on platforms without sessions or process groups.
func detachAttr() *syscall.SysProcAttr { return nil }
