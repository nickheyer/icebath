//go:build unix

package browser

import "syscall"

// detachAttr isolates the browser process in a new session away from terminal signals.
func detachAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
