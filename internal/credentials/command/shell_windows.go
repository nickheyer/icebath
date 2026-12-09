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

// Access to the interpreter's process that puts it in a job
const holding = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE

// The command interpreter running the line as written, which cmd parses itself, with no AutoRun command of the registry run before it
// and no console window shown
func shell(ctx context.Context, line string) *exec.Cmd {
	program := interpreter()
	cmd := exec.CommandContext(ctx, program)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + program + `" /d /s /c "` + line + `"`}
	proc.HideWindow(cmd)
	return cmd
}

// The command interpreter ComSpec names, otherwise the one in the system folder
func interpreter() string {
	if program := os.Getenv("ComSpec"); program != "" {
		return program
	}
	if dir, err := windows.GetSystemDirectory(); err == nil {
		return filepath.Join(dir, "cmd.exe")
	}
	return "cmd.exe"
}

// Runs the command to its end. It starts held, enters a job of its own and only then runs, so every process it starts is in the job from
// the first and stopping it ends the job whole. Where no job can be had, stopping it ends the interpreter alone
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
		log.Debug().Err(err).Msg("A key command runs in no job of its own, so stopping it ends only its command interpreter")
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

// A job of its own holding the process. A process in it that asks to leave it may, as one may leave its group on the other systems, and
// closing the job leaves what it holds running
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

// Runs the thread of a process that started held, the one thread such a process has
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
