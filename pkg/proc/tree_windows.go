//go:build windows

package proc

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// treeState holds the Job Object and root process handle keeping the root PID alive from reuse.
type treeState struct {
	// Guards cmd, pid, job, root, born, loose, killed, waited, and Lasting across concurrent calls.
	mu        sync.Mutex
	cmd       *exec.Cmd
	pid       uint32
	job, root windows.Handle
	// Root process creation timestamp in nanoseconds.
	born int64
	// Error explaining why no Job Object holds the tree, or nil when one does.
	loose  error
	killed bool
	waited bool
}

// rootAccess requests the permissions needed on the root process: job assignment, termination,
// thread/process resume, creation time lookup, and wait synchronization.
const rootAccess = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE | windows.PROCESS_SUSPEND_RESUME |
	windows.PROCESS_QUERY_LIMITED_INFORMATION | windows.SYNCHRONIZE

var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// errNoJob reports that no Job Object is attached to the tree.
var errNoJob = errors.New("proc: no job object attached to process tree")

// jobAccounting mirrors JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

// Start launches cmd suspended, attaches it to a Job Object, and resumes it so every descendant
// enters the job immediately. If Kill runs concurrently while Start is in progress, the process
// and job are terminated before Start returns.
func (t *Tree) Start(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Start suspended in a new console process group so console Ctrl-C does not leak into the child.
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_SUSPENDED
	err := t.begin(cmd)
	cmd.SysProcAttr.CreationFlags &^= windows.CREATE_SUSPENDED
	if err != nil {
		return err
	}
	pid := uint32(cmd.Process.Pid)
	root, err := windows.OpenProcess(rootAccess, false, pid)
	if err != nil {
		return abandon(cmd, err)
	}
	t.mu.Lock()
	limitFlags := t.limitsLocked()
	alreadyKilled := t.killed
	t.mu.Unlock()

	job, loose := newJob(root, limitFlags)
	if alreadyKilled {
		t.mu.Lock()
		t.cmd, t.pid, t.job, t.root, t.born, t.loose = cmd, pid, job, root, bornOf(root), loose
		_ = t.killLocked()
		t.mu.Unlock()
		return nil
	}
	if err := resume(root, pid); err != nil {
		if job != 0 {
			windows.CloseHandle(job)
		}
		windows.CloseHandle(root)
		return abandon(cmd, err)
	}
	t.mu.Lock()
	t.cmd, t.pid, t.job, t.root, t.born, t.loose = cmd, pid, job, root, bornOf(root), loose
	if t.killed {
		_ = t.killLocked()
	}
	t.mu.Unlock()
	return nil
}

// abandon kills and reaps a suspended command that failed setup, returning err.
func abandon(cmd *exec.Cmd, err error) error {
	cmd.Process.Kill()
	cmd.Wait()
	return err
}

// Hold attaches an externally created suspended process to a new Job Object before the caller resumes it.
func (t *Tree) Hold(process windows.Handle) error {
	self := windows.CurrentProcess()
	var root windows.Handle
	if err := windows.DuplicateHandle(self, process, self, &root, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return err
	}
	t.mu.Lock()
	limitFlags := t.limitsLocked()
	t.mu.Unlock()
	job, err := newJob(root, limitFlags)
	if err != nil {
		windows.CloseHandle(root)
		return err
	}
	t.mu.Lock()
	t.job, t.root, t.born, t.loose = job, root, bornOf(root), nil
	if t.killed {
		_ = t.killLocked()
	}
	t.mu.Unlock()
	return nil
}

// Adopt attaches an already running process pid and any descendants returned by below to a new Job Object.
func (t *Tree) Adopt(pid int, below func(pid int) []int) error {
	root, err := windows.OpenProcess(rootAccess, false, uint32(pid))
	if err != nil {
		return err
	}
	t.mu.Lock()
	limitFlags := t.limitsLocked()
	t.mu.Unlock()
	job, err := newJob(root, limitFlags)
	if err != nil {
		windows.CloseHandle(root)
		return err
	}
	for _, d := range below(pid) {
		if process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(d)); err == nil {
			windows.AssignProcessToJobObject(job, process)
			windows.CloseHandle(process)
		}
	}
	t.mu.Lock()
	t.pid, t.job, t.root, t.born, t.loose = uint32(pid), job, root, bornOf(root), nil
	if t.killed {
		_ = t.killLocked()
	}
	t.mu.Unlock()
	return nil
}

// limitsLocked returns Job Object limit flags for t.Lasting. Caller must hold t.mu.
func (t *Tree) limitsLocked() uint32 {
	if t.Lasting {
		return windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	}
	return windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK | windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
}

// newJob creates a Job Object with flags and assigns process to it.
func newJob(process windows.Handle, flags uint32) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	if err = limitJob(job, flags); err == nil {
		err = windows.AssignProcessToJobObject(job, process)
	}
	if err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// limitJob applies extended limit flags to job.
func limitJob(job windows.Handle, flags uint32) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = flags
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)))
	return err
}

// resume resumes a newly created suspended process via NtResumeProcess or by resuming its primary thread.
func resume(process windows.Handle, pid uint32) error {
	if ntResumeProcess.Find() == nil {
		if status, _, _ := ntResumeProcess.Call(uintptr(process)); status != 0 {
			return windows.NTStatus(status)
		}
		return nil
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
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

// bornOf returns the creation time of process in nanoseconds, or 0 on error.
func bornOf(process windows.Handle) int64 {
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(process, &created, &exited, &kernel, &user) != nil {
		return 0
	}
	return created.Nanoseconds()
}

// Held returns nil when a Job Object holds the tree, or the error explaining why none does.
func (t *Tree) Held() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		return nil
	}
	if t.loose != nil {
		return t.loose
	}
	return errNoJob
}

// Born returns the creation time of the root process in nanoseconds, or 0 if unset.
func (t *Tree) Born() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.born
}

// Wait waits for the command to exit and returns cmd.Wait's result. Unless Lasting is set,
// remaining processes in the Job Object are terminated once the root exits.
func (t *Tree) Wait() error {
	t.mu.Lock()
	cmd := t.cmd
	t.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return errors.New("proc: process tree command was not started")
	}
	err := cmd.Wait()
	t.mu.Lock()
	t.waited = true
	if !t.Lasting && t.job != 0 {
		windows.TerminateJobObject(t.job, 1)
	}
	t.mu.Unlock()
	return err
}

// Kill terminates all processes in the tree. If no Job Object is attached, it terminates the
// root process and all live descendants traceable through parent PIDs.
func (t *Tree) Kill() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.killed = true
	return t.killLocked()
}

// killLocked performs termination while t.mu is held.
func (t *Tree) killLocked() error {
	if t.job != 0 {
		return windows.TerminateJobObject(t.job, 1)
	}
	if t.cmd == nil || t.cmd.Process == nil {
		return nil
	}
	below := descendants(t.pid)
	err := t.cmd.Process.Kill()
	for _, pid := range below {
		if process, opened := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid); opened == nil {
			windows.TerminateProcess(process, 1)
			windows.CloseHandle(process)
		}
	}
	return err
}

// descendants returns live processes that trace a valid parent chain back to root, verifying creation
// timestamps at each hop so recycled PIDs break the chain. Creation time lookups are memoized per PID.
func descendants(root uint32) []uint32 {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snapshot)
	parents := map[uint32]uint32{}
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		parents[entry.ProcessID] = entry.ParentProcessID
	}
	type stamp struct {
		at int64
		ok bool
	}
	bornAt := make(map[uint32]stamp, len(parents))
	created := func(pid uint32) (int64, bool) {
		if s, cached := bornAt[pid]; cached {
			return s.at, s.ok
		}
		at, ok := born(pid)
		bornAt[pid] = stamp{at: at, ok: ok}
		return at, ok
	}
	// Cache reachability to root (true = descends from root, false = does not) to avoid re-walking shared ancestors.
	reaches := map[uint32]bool{root: true}
	var below []uint32
	for pid := range parents {
		if pid == root {
			continue
		}
		at := pid
		var chain []uint32
		found := false
		for steps := 0; steps < lineageMost; steps++ {
			if known, cached := reaches[at]; cached {
				found = known
				break
			}
			chain = append(chain, at)
			parent, ok := parents[at]
			if !ok || parent == 0 || parent == at {
				break
			}
			child, okChild := created(at)
			elder, okElder := created(parent)
			if !okChild || !okElder || elder > child {
				break
			}
			at = parent
		}
		for _, node := range chain {
			reaches[node] = found
		}
		if found {
			below = append(below, pid)
		}
	}
	return below
}

// Last toggles whether the tree's Job Object leaves descendants alive when closed.
func (t *Tree) Last(lasting bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return errNoJob
	}
	flags := uint32(windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK)
	if !lasting {
		flags |= windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	}
	if err := limitJob(t.job, flags); err != nil {
		return err
	}
	t.Lasting = lasting
	return nil
}

// Active returns the number of active processes in the tree's Job Object.
func (t *Tree) Active() (uint32, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return 0, errNoJob
	}
	var usage jobAccounting
	err := windows.QueryInformationJobObject(t.job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&usage)),
		uint32(unsafe.Sizeof(usage)), nil)
	return usage.ActiveProcesses, err
}

// Members returns the PIDs of active processes in the tree's Job Object.
func (t *Tree) Members() ([]int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return nil, errNoJob
	}
	// JOBOBJECT_BASIC_PROCESS_ID_LIST: two uint32 counts followed by pointer-sized PIDs.
	word := unsafe.Sizeof(uintptr(0))
	header := 8 / word
	for room := uintptr(64); ; {
		buf := make([]uintptr, header+room)
		err := windows.QueryInformationJobObject(t.job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&buf[0])),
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

// Close releases the tree's OS handles, terminating remaining processes first unless Lasting is set.
func (t *Tree) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var err error
	switch {
	case t.Lasting:
	case t.job != 0:
		err = windows.TerminateJobObject(t.job, 1)
	case t.cmd != nil && t.cmd.Process != nil && !t.waited:
		err = t.cmd.Process.Kill()
	}
	if t.job != 0 {
		windows.CloseHandle(t.job)
		t.job = 0
	}
	if t.root != 0 {
		windows.CloseHandle(t.root)
		t.root = 0
	}
	return err
}
