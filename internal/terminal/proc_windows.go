//go:build windows

package terminal

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Windows does not use POSIX process groups; trees are terminated via job objects or descendant enumeration.
const groups = false

const noFollow = 0

// signalOf always returns 0 on Windows.
func signalOf(*os.ProcessState) int { return 0 }

func brokenPipe(err error) bool {
	return errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_NO_DATA)
}

var peekNamedPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

// readChunk checks PeekNamedPipe and reads available bytes, sleeping timeout if empty.
func readChunk(f *os.File, buf []byte, timeout time.Duration) (int, bool, error) {
	var available uint32
	if r, _, err := peekNamedPipe.Call(f.Fd(), 0, 0, 0, uintptr(unsafe.Pointer(&available)), 0); r == 0 {
		return 0, false, err
	}
	if available == 0 {
		time.Sleep(timeout)
		return 0, false, nil
	}
	n, err := f.Read(buf[:min(int(available), len(buf))])
	if n > 0 {
		return n, true, nil
	}
	if err == nil {
		err = io.EOF
	}
	return 0, false, err
}

// NewSession hides the console window and starts cmd in a new process group.
func NewSession(cmd *exec.Cmd) {
	proc.HideWindow(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
}

func groupOf(pid int) (int, error) { return pid, nil }

// terminate requests graceful termination of pid via taskkill.
func terminate(pid int) { taskkill(false, false, pid) }

func kill(pid int) {
	if h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
		windows.TerminateProcess(h, 1)
		windows.CloseHandle(h)
	}
}

// taskkill runs taskkill.exe on pids, optionally including child trees (/T) and forcing exit (/F).
func taskkill(whole, force bool, pids ...int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := []string{"taskkill"}
	for _, pid := range pids {
		args = append(args, "/PID", strconv.Itoa(pid))
	}
	if whole {
		args = append(args, "/T")
	}
	if force {
		args = append(args, "/F")
	}
	return proc.Helper(ctx, nil, args...).Run()
}

// GroupGone reports whether no processes remain in the job object or root process.
func GroupGone(pgid int) bool {
	if n, held := treeActive(pgid); held {
		return n == 0
	}
	return !Running(pgid)
}

// SignalGroup terminates processes in the job object or root tree, returning ErrGone if none are running.
func SignalGroup(pgid int, force bool) error {
	pids, held := treeMembers(pgid)
	if !held {
		if !Running(pgid) {
			return ErrGone
		}
		return taskkill(true, force, pgid)
	}
	if len(pids) == 0 {
		return ErrGone
	}
	if force {
		return endTree(pgid, 0)
	}
	return taskkill(false, false, pids...)
}

// ErrGone is returned when the target process or tree is no longer running.
var ErrGone = errors.New("The process is no longer running.")

func leadsGroup(int) bool { return false }

// killTree terminates the job object or process tree; for reaped processes, it checks creation time to avoid PID reuse.
func killTree(p *HostProc) error {
	pid := p.Pid()
	if _, exited := p.Poll(); exited {
		if state := p.Cmd.ProcessState; state != nil {
			if usage, ok := state.SysUsage().(*syscall.Rusage); ok {
				endTree(pid, usage.CreationTime.Nanoseconds())
			}
		}
		return nil
	}
	if endTree(pid, 0) == nil {
		return nil
	}
	descendants := term.Descendants(pid)
	if err := taskkill(true, true, pid); err != nil {
		p.Kill()
	}
	for _, d := range descendants {
		kill(d)
	}
	return nil
}

func forceKillTree(p *HostProc) { killTree(p) }

func linkCount(os.FileInfo) uint64 { return 1 }

// lockedDir reports false: Windows has no owner-only directory lock the idle prune could be stuck behind, and a refused delete there is
// usually a handle another process still holds, which the next prune retries.
func lockedDir(os.FileInfo) bool { return false }

// Searchable reports whether path can be opened as a directory.
func Searchable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// Writable reports whether a temporary file can be created in path.
func Writable(path string) bool {
	probe, err := os.CreateTemp(path, ".icebath-probe-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	probe.Close()
	os.Remove(name)
	return true
}

var createPseudoConsole = windows.NewLazySystemDLL("kernel32.dll").NewProc("CreatePseudoConsole")

// ConPTY is available starting in Windows 10 1809.
func ptyAvailable() bool { return createPseudoConsole.Find() == nil }
