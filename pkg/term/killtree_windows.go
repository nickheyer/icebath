//go:build windows

package term

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func killPID(pid int) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 137)
}

// Processes returns a map of live PID to parent PID from a toolhelp snapshot.
// Parent PIDs older than the child's creation time are reset to 0 to account for Windows PID reuse.
func Processes() map[int]int {
	table := map[int]int{}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return table
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		table[int(entry.ProcessID)] = int(entry.ParentProcessID)
	}
	born := map[int]int64{}
	for pid, parent := range table {
		if parent == 0 || parent == pid {
			continue
		}
		child, known := bornAt(born, pid)
		if !known {
			continue
		}
		if since, known := bornAt(born, parent); known && since > child {
			table[pid] = 0
		}
	}
	return table
}

// bornAt returns the cached process creation timestamp, or false if unavailable.
func bornAt(born map[int]int64, pid int) (int64, bool) {
	if at, read := born[pid]; read {
		return at, at != 0
	}
	at := int64(0)
	if h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)); err == nil {
		var created, exited, kernel, user windows.Filetime
		if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) == nil {
			at = created.Nanoseconds()
		}
		windows.CloseHandle(h)
	}
	born[pid] = at
	return at, at != 0
}
