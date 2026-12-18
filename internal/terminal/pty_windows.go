//go:build windows

package terminal

import (
	"errors"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/fence"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// ptyEnter is the newline sequence expected by Windows ConPTY programs.
const ptyEnter = "\r\n"

var errNotTerminated = errors.New("The process could not be stopped.")

// ptyProc manages a background process attached to a Windows pseudo-console.
type ptyProc struct {
	console windows.Handle
	process windows.Handle
	pid     int
	in      *os.File
	// Read end of the pipe the pseudo-console writes its output to, opened for overlapped reads.
	out    windows.Handle
	done   chan struct{}
	code   *int
	mu     sync.Mutex
	closed bool
	// Creation timestamp used to identify the process tree's job object after the process exits.
	born int64
	// Held by the reader while it reads and waits, and by Close while it closes what the reader uses.
	live sync.Mutex
	// Synchronization events for the reader: arrived signals read completion, gone signals process exit, and quit signals PTY close.
	// gone and quit remain signaled once set.
	arrived, gone, quit windows.Handle
	// One read is kept pending on the pipe from call to call. It fills chunk, and rest is what the caller's buffer did not take.
	over    windows.Overlapped
	pending bool
	chunk   []byte
	rest    []byte
}

// startPty launches argv in a new Windows pseudo-console with the given dimensions.
func startPty(argv []string, dir string, env []string, rows, cols int) (*ptyProc, error) {
	var inRead, inWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, err
	}
	outRead, outWrite, err := overlappedPipe()
	if err != nil {
		windows.CloseHandle(inRead)
		windows.CloseHandle(inWrite)
		return nil, err
	}
	var console windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: int16(cols), Y: int16(rows)}, inRead, outWrite, 0, &console); err != nil {
		for _, h := range []windows.Handle{inRead, inWrite, outRead, outWrite} {
			windows.CloseHandle(h)
		}
		return nil, err
	}
	windows.CloseHandle(inRead)
	windows.CloseHandle(outWrite)
	p := &ptyProc{console: console, in: os.NewFile(uintptr(inWrite), "conpty-in"), out: outRead, done: make(chan struct{}),
		chunk: make([]byte, 4096)}
	err = p.events()
	if err == nil {
		err = p.spawn(argv, dir, env)
	}
	if err != nil {
		windows.ClosePseudoConsole(console)
		p.in.Close()
		p.release()
		return nil, err
	}
	go func() {
		windows.WaitForSingleObject(p.process, windows.INFINITE)
		var code uint32
		if windows.GetExitCodeProcess(p.process, &code) == nil {
			c := int(code)
			p.code = &c
		}
		close(p.done)
		// The console host holds the write end of the output pipe until the pseudo-console is closed, so a read waiting on the pipe
		// ends only then. Closing it can block until the last output is read, which is why the exit is announced, and the reader's
		// wait ended, first.
		p.mu.Lock()
		if p.gone != 0 {
			windows.SetEvent(p.gone)
		}
		console := p.console
		p.console = 0
		p.mu.Unlock()
		if console != 0 {
			windows.ClosePseudoConsole(console)
		}
	}()
	return p, nil
}

// overlappedPipe creates a named pipe with an overlapped read end so reads can wait alongside cancellation events (unlike CreatePipe).
// The random single-use pipe name allows only one local instance and rejects remote clients. The write end is synchronous for ConPTY
// and child process compatibility.
func overlappedPipe() (windows.Handle, windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(`\\.\pipe\icebath-out-` + strconv.Itoa(os.Getpid()) + "-" + strs.Token(16))
	if err != nil {
		return 0, 0, err
	}
	read, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_INBOUND|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 64<<10, 0, nil)
	if err != nil {
		return 0, 0, err
	}
	write, err := windows.CreateFile(name, windows.GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		windows.CloseHandle(read)
		return 0, 0, err
	}
	return read, write, nil
}

// events allocates manual-reset events for the reader. Each starts unsignaled, and each new read resets the read-completion event.
func (p *ptyProc) events() error {
	for _, event := range []*windows.Handle{&p.arrived, &p.gone, &p.quit} {
		made, err := windows.CreateEvent(nil, 1, 0, nil)
		if err != nil {
			return err
		}
		*event = made
	}
	return nil
}

// release ends the reader's wait, then closes the output pipe and the events the reader waits on.
func (p *ptyProc) release() {
	if p.quit != 0 {
		windows.SetEvent(p.quit)
	}
	p.live.Lock()
	defer p.live.Unlock()
	if p.out != 0 {
		if p.pending {
			// Wait for the cancelled overlapped read to complete because Windows writes into buf and overlapped until completion.
			windows.CancelIoEx(p.out, &p.over)
			var n uint32
			windows.GetOverlappedResult(p.out, &p.over, &n, true)
			p.pending = false
		}
		windows.CloseHandle(p.out)
		p.out = 0
	}
	for _, event := range []*windows.Handle{&p.arrived, &p.gone, &p.quit} {
		if *event != 0 {
			windows.CloseHandle(*event)
			*event = 0
		}
	}
}

// spawn starts the process suspended, assigns it to a job object (trees_windows.go) so all descendants are tracked, and resumes it.
func (p *ptyProc) spawn(argv []string, dir string, env []string) error {
	// The operating system holds the locked skills before the shell starts, since Windows holds them on the files for every process.
	fence.Hold()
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
	si.Flags |= windows.STARTF_USESTDHANDLES
	cmdline, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(argv))
	if err != nil {
		return err
	}
	var cwd *uint16
	if dir != "" {
		if cwd, err = windows.UTF16PtrFromString(dir); err != nil {
			return err
		}
	}
	sorted := append([]string(nil), env...)
	sort.Strings(sorted)
	block := utf16.Encode([]rune(strings.Join(sorted, "\x00") + "\x00\x00"))
	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED)
	if err := windows.CreateProcess(nil, cmdline, nil, nil, false, flags, &block[0], cwd, &si.StartupInfo, &pi); err != nil {
		return err
	}
	defer windows.CloseHandle(pi.Thread)
	// Allow background processes in this Job Object to outlive icebath, matching standard background job behavior.
	held := &proc.Tree{Lasting: true}
	err = held.Hold(pi.Process)
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		held.Close()
		windows.TerminateProcess(pi.Process, 1)
		windows.CloseHandle(pi.Process)
		return err
	}
	p.process, p.pid, p.born = pi.Process, int(pi.ProcessId), held.Born()
	if err == nil {
		keepTree(p.pid, held)
		return nil
	}
	log.Debug().Int("pid", p.pid).Err(err).Msg("Command has no separate job object; only known descendants will be terminated on exit")
	return nil
}

func (p *ptyProc) Pid() int { return p.pid }

// ReadLive waits for output for as long as the process lives, with no time limit and without waking in between: the wait ends when
// output arrives, when the process exits, and when the PTY closes. It reports ready=false with no error once the process has exited,
// and io.EOF when the PTY is closed or the pseudo-console is gone. A job has one reader, and only that reader calls ReadLive and
// ReadWithin.
func (p *ptyProc) ReadLive(buf []byte) (int, bool, error) {
	if !p.Alive() {
		return 0, false, nil
	}
	return p.take(buf, windows.INFINITE, true)
}

// ReadWithin reads output from the pseudo-console, waiting up to timeout before returning ready=false.
// Bounds post-exit draining once the child process exits.
func (p *ptyProc) ReadWithin(buf []byte, timeout time.Duration) (int, bool, error) {
	if timeout <= 0 {
		return 0, false, nil
	}
	return p.take(buf, uint32(min(max(timeout.Milliseconds(), 1), 1<<30)), false)
}

// take reads output from the pseudo-console, waiting up to wait milliseconds (or indefinitely when wait is windows.INFINITE).
// Waits on the overlapped read event alongside PTY close and (for live reads) process exit. Pending reads continue across calls.
func (p *ptyProc) take(buf []byte, wait uint32, live bool) (int, bool, error) {
	p.live.Lock()
	defer p.live.Unlock()
	if p.out == 0 {
		return 0, false, io.EOF
	}
	if len(p.rest) == 0 {
		if !p.pending {
			var n uint32
			p.over = windows.Overlapped{HEvent: p.arrived}
			err := windows.ReadFile(p.out, p.chunk, &n, &p.over)
			switch {
			case err == nil:
				return p.got(buf)
			case !errors.Is(err, windows.ERROR_IO_PENDING):
				return 0, false, io.EOF
			}
			p.pending = true
		}
		handles := []windows.Handle{p.arrived, p.quit}
		if live {
			handles = append(handles, p.gone)
		}
		event, err := windows.WaitForMultipleObjects(handles, false, wait)
		switch {
		case err != nil:
			return 0, false, err
		case event == windows.WAIT_OBJECT_0:
			return p.got(buf)
		case event == windows.WAIT_OBJECT_0+1:
			return 0, false, io.EOF
		}
		// The time ran out, or the process exited with nothing read.
		return 0, false, nil
	}
	n := copy(buf, p.rest)
	p.rest = p.rest[n:]
	return n, true, nil
}

// got retrieves bytes from a completed overlapped read into buf. An error or zero-byte read indicates the pseudo-console closed the pipe.
func (p *ptyProc) got(buf []byte) (int, bool, error) {
	var read uint32
	err := windows.GetOverlappedResult(p.out, &p.over, &read, false)
	p.pending = false
	if err != nil || read == 0 {
		return 0, false, io.EOF
	}
	n := copy(buf, p.chunk[:read])
	p.rest = p.chunk[n:read]
	return n, true, nil
}

func (p *ptyProc) Write(data []byte) error {
	_, err := p.in.Write(data)
	return err
}

func (p *ptyProc) Alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *ptyProc) Wait() { <-p.done }

func (p *ptyProc) ExitStatus() *int {
	if p.Alive() {
		return nil
	}
	return p.code
}

// Terminate stops the process tree via its job object, or falls back to terminating known descendants.
func (p *ptyProc) Terminate(bool) bool {
	if endTree(p.pid, p.born) != nil {
		if !p.Alive() {
			return true
		}
		descendants := term.Descendants(p.pid)
		windows.TerminateProcess(p.process, 1)
		for _, d := range descendants {
			kill(d)
		}
	}
	select {
	case <-p.done:
		return true
	case <-time.After(2 * time.Second):
		return !p.Alive()
	}
}

// SendEOF writes the Windows Ctrl+Z EOF byte.
func (p *ptyProc) SendEOF() error { return p.Write([]byte{26}) }

// Close closes the pseudo-console and pipes, terminating any running process.
func (p *ptyProc) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	if p.console != 0 {
		windows.ClosePseudoConsole(p.console)
		p.console = 0
	}
	if p.in != nil {
		p.in.Close()
		p.in = nil
	}
	p.release()
	if p.Alive() && !p.Terminate(true) {
		return errNotTerminated
	}
	if p.process != 0 {
		windows.CloseHandle(p.process)
		p.process = 0
	}
	p.closed = true
	return nil
}
