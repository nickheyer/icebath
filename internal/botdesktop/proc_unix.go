//go:build !windows

package botdesktop

import (
	"os"
	"syscall"
)

func pgid(pid int) (int, error) { return syscall.Getpgid(pid) }

func sessionAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

const sigterm = syscall.SIGTERM

func root() bool { return os.Geteuid() == 0 }
