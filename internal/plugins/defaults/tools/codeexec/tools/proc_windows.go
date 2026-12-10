//go:build windows

package tools

import (
	"os/exec"
	"strconv"
	"syscall"

	system "golang.org/x/sys/windows"
)

// parentHandle passes an inheritable SYNCHRONIZE handle for the parent process so the Windows watchdog exits with icebath.
func parentHandle(env map[string]string, cmd *exec.Cmd) func() {
	h, err := system.OpenProcess(system.SYNCHRONIZE, true, system.GetCurrentProcessId())
	if err != nil || h == 0 {
		delete(env, "ICEBATH_KERNEL_PARENT_PROCESS_HANDLE")
		return func() {}
	}
	env["ICEBATH_KERNEL_PARENT_PROCESS_HANDLE"] = strconv.FormatUint(uint64(h), 10)
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.AdditionalInheritedHandles = append(cmd.SysProcAttr.AdditionalInheritedHandles, syscall.Handle(h))
	return func() { system.CloseHandle(h) }
}
