package term

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Process represents a child process attached to a Windows ConPTY.
type Process struct {
	mu        sync.Mutex
	procMu    sync.RWMutex
	closed    bool
	closeOnce sync.Once
	console   windows.Handle
	process   windows.Handle
	pid       int
	in        *os.File
	out       *os.File
	reaped    chan struct{}
	done      chan struct{}
	// flushed is closed once the exited child's pseudoconsole is closed and its last output has reached the pipe.
	flushed chan struct{}
	exit    Exit
}

// StartProcess launches command c attached to a new ConPTY of size cols by rows.
func StartProcess(c Command, cols, rows int) (*Process, error) {
	var inRead, inWrite, outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, err
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		windows.CloseHandle(inRead)
		windows.CloseHandle(inWrite)
		return nil, err
	}
	var console windows.Handle
	cols, rows = ClampSize(cols, rows)
	size := windows.Coord{X: int16(cols), Y: int16(rows)}
	if err := windows.CreatePseudoConsole(size, inRead, outWrite, 0, &console); err != nil {
		for _, h := range []windows.Handle{inRead, inWrite, outRead, outWrite} {
			windows.CloseHandle(h)
		}
		return nil, err
	}
	windows.CloseHandle(inRead)
	windows.CloseHandle(outWrite)
	p := &Process{console: console, in: os.NewFile(uintptr(inWrite), "conpty-in"), out: os.NewFile(uintptr(outRead), "conpty-out"),
		reaped: make(chan struct{}), done: make(chan struct{}), flushed: make(chan struct{})}
	if err := p.spawn(c); err != nil {
		windows.ClosePseudoConsole(console)
		p.in.Close()
		p.out.Close()
		return nil, err
	}
	go p.wait()
	return p, nil
}

// spawn starts the child process with the ConPTY attribute attached.
func (p *Process) spawn(c Command) error {
	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return err
	}
	defer attrs.Delete()
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&p.console)), unsafe.Sizeof(p.console)); err != nil {
		return err
	}
	si := &windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(*si))
	line := windows.ComposeCommandLine(append([]string{c.Path}, c.Args...))
	cmdline, err := windows.UTF16PtrFromString(line)
	if err != nil {
		return err
	}
	var dir *uint16
	if c.Dir != "" {
		if dir, err = windows.UTF16PtrFromString(c.Dir); err != nil {
			return err
		}
	}
	env, err := environBlock(c.Env)
	if err != nil {
		return err
	}
	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT)
	if err := windows.CreateProcess(nil, cmdline, nil, nil, false, flags, env, dir, &si.StartupInfo, &pi); err != nil {
		return err
	}
	windows.CloseHandle(pi.Thread)
	p.process, p.pid = pi.Process, int(pi.ProcessId)
	return nil
}

// environBlock builds a NUL-terminated UTF-16 environment block, or nil to inherit.
func environBlock(env []string) (*uint16, error) {
	if len(env) == 0 {
		return nil, nil
	}
	var block []uint16
	for _, kv := range env {
		u, err := windows.UTF16FromString(kv)
		if err != nil {
			return nil, err
		}
		block = append(block, u...)
	}
	block = append(block, 0)
	return &block[0], nil
}

// wait waits for the child process to exit, records its Exit status, and closes the pseudoconsole. The console host holds the write
// end of the output pipe until the pseudoconsole is closed, so a Read blocked on that pipe ends only then. Done is closed before the
// pseudoconsole, because closing it can block until the last output is read from the pipe.
func (p *Process) wait() {
	windows.WaitForSingleObject(p.process, windows.INFINITE)
	var code uint32
	if err := windows.GetExitCodeProcess(p.process, &code); err != nil {
		p.exit = Exit{Code: 1, Err: err}
	} else {
		p.exit = Exit{Code: int(code)}
	}
	close(p.reaped)
	close(p.done)
	p.hangup()
	p.procMu.Lock()
	if p.process != 0 {
		windows.CloseHandle(p.process)
		p.process = 0
	}
	p.procMu.Unlock()
	close(p.flushed)
}

// hangup closes the pseudoconsole if it is still open. That flushes the console's output into the output pipe and breaks the pipe, so
// Read returns os.ErrClosed once everything is read.
func (p *Process) hangup() {
	p.mu.Lock()
	console := p.console
	p.console, p.closed = 0, true
	p.mu.Unlock()
	if console != 0 {
		windows.ClosePseudoConsole(console)
	}
}

// Read reads output from the ConPTY pipe, normalizing broken-pipe errors to os.ErrClosed.
func (p *Process) Read(b []byte) (int, error) {
	n, err := p.out.Read(b)
	if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, syscall.ERROR_BROKEN_PIPE) {
		return n, os.ErrClosed
	}
	return n, err
}

// Write writes input to the ConPTY pipe.
func (p *Process) Write(b []byte) (int, error) { return p.in.Write(b) }

// Resize updates the ConPTY dimensions to cols by rows, bounded by ClampSize.
func (p *Process) Resize(cols, rows int) error {
	cols, rows = ClampSize(cols, rows)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	return windows.ResizePseudoConsole(p.console, windows.Coord{X: int16(cols), Y: int16(rows)})
}

// Pid returns the child process ID.
func (p *Process) Pid() int { return p.pid }

// Done returns a channel closed when the child process exits.
func (p *Process) Done() <-chan struct{} { return p.done }

// Exit returns the child process exit status once Done is closed.
func (p *Process) Exit() Exit { return p.exit }

// Cwd reads the child process working directory directly from its process handle's PEB, or "" once reaped or unavailable.
func (p *Process) Cwd() string {
	select {
	case <-p.reaped:
		return ""
	default:
	}
	p.procMu.RLock()
	defer p.procMu.RUnlock()
	select {
	case <-p.reaped:
		return ""
	default:
	}
	h := p.process
	if h == 0 {
		return ""
	}
	var info windows.PROCESS_BASIC_INFORMATION
	var got uint32
	if err := windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), &got); err != nil {
		return ""
	}
	var peb windows.PEB
	if err := windows.ReadProcessMemory(h, uintptr(unsafe.Pointer(info.PebBaseAddress)), (*byte)(unsafe.Pointer(&peb)), unsafe.Sizeof(peb), nil); err != nil {
		return ""
	}
	var params windows.RTL_USER_PROCESS_PARAMETERS
	if err := windows.ReadProcessMemory(h, uintptr(unsafe.Pointer(peb.ProcessParameters)), (*byte)(unsafe.Pointer(&params)), unsafe.Sizeof(params), nil); err != nil {
		return ""
	}
	dir := params.CurrentDirectory.DosPath
	if dir.Length == 0 || dir.Buffer == nil {
		return ""
	}
	buf := make([]uint16, dir.Length/2)
	if err := windows.ReadProcessMemory(h, uintptr(unsafe.Pointer(dir.Buffer)), (*byte)(unsafe.Pointer(&buf[0])), uintptr(dir.Length), nil); err != nil {
		return ""
	}
	return strings.TrimSuffix(windows.UTF16ToString(buf), `\`)
}

// Close closes the ConPTY idempotently and kills the process tree if it does not exit within closeGrace. The output pipe is closed
// once the exited child's last output has reached it, or closeGrace after the exit when nothing reads the pipe, since the console
// host cannot finish writing to a full pipe.
func (p *Process) Close() {
	p.closeOnce.Do(func() {
		p.in.Close()
		p.hangup()
		timer := time.NewTimer(closeGrace)
		select {
		case <-p.done:
			timer.Stop()
		case <-timer.C:
			killTree(p.Pid())
			<-p.done
		}
		drain := time.NewTimer(closeGrace)
		select {
		case <-p.flushed:
			drain.Stop()
		case <-drain.C:
		}
		p.out.Close()
	})
	<-p.done
}

// windowsShells lists preferred Windows shells in fallback order.
var windowsShells = []string{"pwsh.exe", "powershell.exe", "cmd.exe"}

// defaultShell returns the first available shell on PATH, or "cmd.exe".
func defaultShell() string {
	for _, name := range windowsShells {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return "cmd.exe"
}
