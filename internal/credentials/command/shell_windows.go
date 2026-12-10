//go:build windows

package command

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// holding requests process access rights needed to assign the command to a Windows Job object.
const holding = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE

// shell runs line via cmd.exe without AutoRun scripts or a visible console window.
func shell(ctx context.Context, line string) *exec.Cmd {
	program := interpreter()
	cmd := exec.CommandContext(ctx, program)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + program + `" /d /s /c "` + line + `"`}
	proc.HideWindow(cmd)
	return cmd
}

// interpreter returns the path to cmd.exe from ComSpec or the Windows system directory.
func interpreter() string {
	if program := os.Getenv("ComSpec"); program != "" {
		return program
	}
	if dir, err := windows.GetSystemDirectory(); err == nil {
		return filepath.Join(dir, "cmd.exe")
	}
	return "cmd.exe"
}

// run starts cmd suspended, assigns it to a Job object so cancellation terminates child processes, then resumes it.
func run(cmd *exec.Cmd) error {
	var job atomic.Uintptr
	cmd.Cancel = func() error {
		if held := windows.Handle(job.Load()); held != 0 {
			return windows.TerminateJobObject(held, 1)
		}
		return cmd.Process.Kill()
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		return err
	}
	if held, err := hold(cmd.Process.Pid); err != nil {
		log.Debug().Err(err).Msg("Key command running without a Windows Job object; cancellation terminates only the shell")
	} else {
		job.Store(uintptr(held))
		defer windows.CloseHandle(held)
	}
	if err := resume(cmd.Process.Pid); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return err
	}
	return cmd.Wait()
}

// hold creates a Windows Job object allowing breakaway and assigns pid to it.
func hold(pid int) (windows.Handle, error) {
	process, err := windows.OpenProcess(holding, false, uint32(pid))
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(process)
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)),
		uint32(unsafe.Sizeof(limits))); err == nil {
		err = windows.AssignProcessToJobObject(job, process)
	}
	if err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// resume resumes the main thread of suspended process pid.
func resume(pid int) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != uint32(pid) {
			continue
		}
		thread, opened := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if opened != nil {
			return opened
		}
		_, resumed := windows.ResumeThread(thread)
		windows.CloseHandle(thread)
		return resumed
	}
	return err
}
