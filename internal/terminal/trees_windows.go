//go:build windows

package terminal

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"unsafe"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Windows tracks process trees (root PIDs from NewSession) using job objects keyed by root PID.
var trees = struct {
	sync.Mutex
	held map[int]*tree
}{held: map[int]*tree{}}

// tree stores a Windows job object and an open root process handle to prevent PID reuse.
type tree struct {
	job  windows.Handle
	root windows.Handle
	// Root process creation timestamp.
	born int64
	// When true, closing the last handle terminates all processes in the job.
	owned bool
}

// Default job limits allowing child processes to break away into their own jobs.
const jobLimits = windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK

// Access rights required on the root process handle.
const rootAccess = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE | windows.PROCESS_SUSPEND_RESUME |
	windows.PROCESS_QUERY_LIMITED_INFORMATION | windows.SYNCHRONIZE

var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION layout missing from golang.org/x/sys/windows.
type jobAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

// rooted reports whether cmd starts as a new process group root.
func rooted(cmd *exec.Cmd) bool {
	return cmd.SysProcAttr != nil && cmd.SysProcAttr.CreationFlags&windows.CREATE_NEW_PROCESS_GROUP != 0
}

// launch starts cmd suspended, assigns its process tree to a job object, and resumes it.
func launch(cmd *exec.Cmd) error {
	if !rooted(cmd) || ntResumeProcess.Find() != nil {
		return cmd.Start()
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	err := cmd.Start()
	cmd.SysProcAttr.CreationFlags &^= windows.CREATE_SUSPENDED
	if err != nil {
		return err
	}
	pid := cmd.Process.Pid
	root, err := windows.OpenProcess(rootAccess, false, uint32(pid))
	if err != nil {
		return abandon(cmd, err)
	}
	job, err := jobFor(root)
	if err != nil {
		log.Debug().Int("pid", pid).Err(err).Msg("Command has no separate job object; only known descendants will be terminated on exit")
	}
	if status, _, _ := ntResumeProcess.Call(uintptr(root)); status != 0 {
		if job != 0 {
			windows.CloseHandle(job)
		}
		windows.CloseHandle(root)
		return abandon(cmd, windows.NTStatus(status))
	}
	if job == 0 {
		windows.CloseHandle(root)
		return nil
	}
	keepTree(pid, &tree{job: job, root: root, born: bornOf(root)})
	return nil
}

// abandon kills a suspended process that failed during job setup and returns err.
func abandon(cmd *exec.Cmd, err error) error {
	cmd.Process.Kill()
	cmd.Wait()
	return err
}

// enter adopts an already-started process group root and its descendants into a job object.
func enter(cmd *exec.Cmd) {
	if cmd.Process == nil || !rooted(cmd) {
		return
	}
	pid := cmd.Process.Pid
	trees.Lock()
	defer trees.Unlock()
	if trees.held[pid] != nil {
		return
	}
	pruneTreesLocked()
	if _, err := adoptLocked(pid); err != nil && Running(pid) {
		log.Debug().Int("pid", pid).Err(err).Msg("Command has no separate job object; only known descendants will be terminated on exit")
	}
}

// jobFor creates a new Windows job object assigned to process.
func jobFor(process windows.Handle) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	if err = limitJob(job, jobLimits); err == nil {
		err = windows.AssignProcessToJobObject(job, process)
	}
	if err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// limitJob sets the job object's limit flags.
func limitJob(job windows.Handle, flags uint32) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = flags
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)))
	return err
}

// bornOf returns the process creation timestamp, or 0 if unreadable.
func bornOf(process windows.Handle) int64 {
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(process, &created, &exited, &kernel, &user) != nil {
		return 0
	}
	return created.Nanoseconds()
}

// keepTree records a tree under its root PID after pruning finished trees.
func keepTree(pid int, t *tree) {
	trees.Lock()
	defer trees.Unlock()
	pruneTreesLocked()
	trees.held[pid] = t
}

// adoptLocked attaches pid and its descendants to a new job object. Caller must hold trees.Lock().
func adoptLocked(pid int) (*tree, error) {
	if pid <= 0 || pid == os.Getpid() {
		return nil, ErrGone
	}
	root, err := windows.OpenProcess(rootAccess, false, uint32(pid))
	if err != nil {
		return nil, err
	}
	job, err := jobFor(root)
	if err != nil {
		windows.CloseHandle(root)
		return nil, err
	}
	for _, d := range term.Descendants(pid) {
		if process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(d)); err == nil {
			windows.AssignProcessToJobObject(job, process)
			windows.CloseHandle(process)
		}
	}
	t := &tree{job: job, root: root, born: bornOf(root)}
	trees.held[pid] = t
	return t, nil
}

// pruneTreesLocked closes and removes trees with no active processes. Caller must hold trees.Lock().
func pruneTreesLocked() {
	for pid, t := range trees.held {
		if n, err := jobActive(t.job); err == nil && n == 0 {
			windows.CloseHandle(t.job)
			windows.CloseHandle(t.root)
			delete(trees.held, pid)
		}
	}
}

// treeActive returns the active process count for pid's tree and whether the tree is tracked.
func treeActive(pid int) (uint32, bool) {
	trees.Lock()
	defer trees.Unlock()
	t := trees.held[pid]
	if t == nil {
		return 0, false
	}
	n, err := jobActive(t.job)
	if err != nil {
		return 1, true
	}
	return n, true
}

// treeMembers returns the PIDs of active processes in pid's tree and whether the tree is tracked.
func treeMembers(pid int) ([]int, bool) {
	trees.Lock()
	defer trees.Unlock()
	t := trees.held[pid]
	if t == nil {
		return nil, false
	}
	pids, err := jobMembers(t.job)
	return pids, err == nil
}

// endTree terminates all processes in pid's tree if born matches (or is 0), returning ErrGone if missing.
func endTree(pid int, born int64) error {
	trees.Lock()
	defer trees.Unlock()
	t := trees.held[pid]
	if t == nil || born != 0 && t.born != born {
		return ErrGone
	}
	return windows.TerminateJobObject(t.job, 1)
}

// jobActive returns the active process count in job.
func jobActive(job windows.Handle) (uint32, error) {
	var usage jobAccounting
	err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&usage)),
		uint32(unsafe.Sizeof(usage)), nil)
	return usage.ActiveProcesses, err
}

// jobMembers returns all process IDs from JOBOBJECT_BASIC_PROCESS_ID_LIST.
func jobMembers(job windows.Handle) ([]int, error) {
	word := unsafe.Sizeof(uintptr(0))
	header := 8 / word
	for room := uintptr(64); ; {
		buf := make([]uintptr, header+room)
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&buf[0])),
			uint32(uintptr(len(buf))*word), nil)
		counts := (*[2]uint32)(unsafe.Pointer(&buf[0]))
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			room = max(room*2, uintptr(counts[0])+16)
			continue
		}
		if err != nil {
			return nil, err
		}
		pids := make([]int, 0, counts[1])
		for _, id := range buf[header : header+uintptr(counts[1])] {
			pids = append(pids, int(id))
		}
		return pids, nil
	}
}
