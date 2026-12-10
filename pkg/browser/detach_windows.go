package browser

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// detachAttr detaches the browser process from the console and process group.
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
}
