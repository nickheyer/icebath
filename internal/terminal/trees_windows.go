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

// Windows has no process groups. The tree of a process started as a root of its own (NewSession) is held in a job object instead, which
// holds every process the tree starts, those whose parent ended included, and ends them all at once. The trees are kept by their root's pid
var trees = struct {
	sync.Mutex
	held map[int]*tree
}{held: map[int]*tree{}}

// A job holding a tree, with its root's process held open so the root's pid names no other process while the tree is kept
type tree struct {
	job  windows.Handle
	root windows.Handle
	// Creation time of the root
	born int64
	// The job ends what it holds once its last handle closes, as Windows closes it when icebath ends however it ends
	owned bool
}

// What every job allows: a process that asks to leave its job may, as one may leave its group on the other systems
const jobLimits = windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK

// Access to the root of a tree: to put it in a job, run it once it is there, end it and read when it was made
const rootAccess = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE | windows.PROCESS_SUSPEND_RESUME |
	windows.PROCESS_QUERY_LIMITED_INFORMATION | windows.SYNCHRONIZE

var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION, which golang.org/x/sys/windows leaves out
type jobAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

// Whether the command was made the root of a tree of its own
func rooted(cmd *exec.Cmd) bool {
	return cmd.SysProcAttr != nil && cmd.SysProcAttr.CreationFlags&windows.CREATE_NEW_PROCESS_GROUP != 0
}

// Starts the command. A root of its own starts held, enters a job of its own and only then runs, so every process of its tree is in the job
// from the first. Where no job can be had it runs in none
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
		log.Debug().Int("pid", pid).Err(err).Msg("A command has no separate job object, so only its known descendants are ended with it")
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

// Ends a command that started held and could not be run, waits for it and answers why
func abandon(cmd *exec.Cmd, err error) error {
	cmd.Process.Kill()
	cmd.Wait()
	return err
}

// Holds a root of its own its caller started, and the descendants it has by now, in a job of their own, unless a job holds it already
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
		log.Debug().Int("pid", pid).Err(err).Msg("A command has no separate job object, so only its known descendants are ended with it")
	}
}

// A job of its own holding the process, which lets a process that asks leave it and no handle of which a child inherits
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

// Sets the limits of a job to the flags alone
func limitJob(job windows.Handle, flags uint32) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = flags
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)))
	return err
}

// Creation time of the process, zero when it can't be read
func bornOf(process windows.Handle) int64 {
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(process, &created, &exited, &kernel, &user) != nil {
		return 0
	}
	return created.Nanoseconds()
}

// keepTree saves the tree under its root's pid, after it closes the trees that have no processes left
func keepTree(pid int, t *tree) {
	trees.Lock()
	defer trees.Unlock()
	pruneTreesLocked()
	trees.held[pid] = t
}

// Holds a running process and the descendants it has in a job of their own, kept as its tree. Never icebath itself. The caller holds the
// lock of the trees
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

// pruneTreesLocked closes the trees that have no processes left, which no process can join again. The caller holds the trees' lock
func pruneTreesLocked() {
	for pid, t := range trees.held {
		if n, err := jobActive(t.job); err == nil && n == 0 {
			windows.CloseHandle(t.job)
			windows.CloseHandle(t.root)
			delete(trees.held, pid)
		}
	}
}

// How many processes of the tree kept under the pid run, and whether one is kept. One whose count can't be read counts as running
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

// The pids of the processes of the tree kept under the pid, and whether one is kept whose processes can be listed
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

// Ends every process of the tree kept under the pid at once. A creation time names the root the tree must have, for a pid the caller no
// longer holds. ErrGone when no such tree is kept
func endTree(pid int, born int64) error {
	trees.Lock()
	defer trees.Unlock()
	t := trees.held[pid]
	if t == nil || born != 0 && t.born != born {
		return ErrGone
	}
	return windows.TerminateJobObject(t.job, 1)
}

// How many processes of the job run
func jobActive(job windows.Handle) (uint32, error) {
	var usage jobAccounting
	err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&usage)),
		uint32(unsafe.Sizeof(usage)), nil)
	return usage.ActiveProcesses, err
}

// The pids of the processes of the job, from its JOBOBJECT_BASIC_PROCESS_ID_LIST: two counts in the first eight bytes, then a word a pid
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
