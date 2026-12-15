//go:build windows

package proc

import (
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// enclosure holds the Job Object created by Enclose for this process, or 0 if unavailable.
var enclosure struct {
	sync.Mutex
	job windows.Handle
}

// LineageKnown reports true because Windows supports inspecting Job Objects and process parent chains.
func LineageKnown() bool {
	return true
}

// Enclose places this process in a Job Object without breakaway so every descendant joins it and
// stays inside even after intermediate parents exit. If nested jobs are unavailable, it falls back
// to parent-PID checks and returns the error.
func Enclose() (Enclosure, error) {
	enclosure.Lock()
	defer enclosure.Unlock()
	if enclosure.job != 0 {
		return ByJob, nil
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return ByParents, err
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		windows.CloseHandle(job)
		return ByParents, err
	}
	enclosure.job = job
	return ByJob, nil
}

// Started reports whether pid was started by this process or a descendant, using the enclosing Job
// Object when active or walking parent PIDs otherwise.
func Started(pid int) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	enclosure.Lock()
	job := enclosure.job
	enclosure.Unlock()
	if job == 0 || isProcessInJob.Find() != nil {
		return Descends(pid, os.Getpid())
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// Fail closed when the process cannot be opened to prove it sits outside the job.
		return true
	}
	defer windows.CloseHandle(process)
	var inside int32
	if ok, _, _ := isProcessInJob.Call(uintptr(process), uintptr(job), uintptr(unsafe.Pointer(&inside))); ok == 0 {
		return true
	}
	return inside != 0
}

// born returns the creation timestamp of pid in nanoseconds, or false if the process cannot be opened.
func born(pid uint32) (int64, bool) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(process)
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(process, &created, &exited, &kernel, &user) != nil {
		return 0, false
	}
	return created.Nanoseconds(), true
}

// Descends reports whether pid equals ancestor or traces a live parent chain back to ancestor,
// checking creation timestamps at each hop so recycled PIDs break the chain.
func Descends(pid, ancestor int) bool {
	if pid <= 0 || ancestor <= 0 {
		return false
	}
	if pid == ancestor {
		return true
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snapshot)
	parents := map[uint32]uint32{}
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		parents[entry.ProcessID] = entry.ParentProcessID
	}
	at := uint32(pid)
	child, okChild := born(at)
	if !okChild {
		return false
	}
	for steps := 0; steps < lineageMost; steps++ {
		parent, known := parents[at]
		if !known || parent == 0 || parent == at {
			return false
		}
		elder, okElder := born(parent)
		if !okElder || elder > child {
			return false
		}
		if int(parent) == ancestor {
			return true
		}
		at, child = parent, elder
	}
	return false
}

// Seated reports whether pid runs attached to a console host in an interactive logon session
// (session != 0), returning the console host PID.
func Seated(pid int) (anchor int, ok bool) {
	var session uint32
	if pid <= 0 || windows.ProcessIdToSessionId(uint32(pid), &session) != nil || session == 0 {
		return 0, false
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(process)
	// ProcessConsoleHostProcess encodes flags in the low two bits of the returned value.
	var host uintptr
	if err := windows.NtQueryInformationProcess(process, windows.ProcessConsoleHostProcess, unsafe.Pointer(&host), uint32(unsafe.Sizeof(host)),
		nil); err != nil || host&^3 == 0 {
		return 0, false
	}
	return int(host &^ 3), true
}

// Cgroups returns nil on Windows.
func Cgroups(int) []string {
	return nil
}

// Born returns the creation timestamp of pid in nanoseconds, or false if unavailable.
func Born(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	return born(uint32(pid))
}

// Session returns false on Windows, which has no POSIX session IDs.
func Session(int) (int, bool) {
	return 0, false
}
