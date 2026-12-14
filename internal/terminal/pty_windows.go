//go:build windows

package terminal

import (
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"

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
	out     *os.File
	done    chan struct{}
	code    *int
	mu      sync.Mutex
	closed  bool
	// Creation timestamp used to identify the process tree's job object after the process exits.
	born int64
}

// startPty launches argv in a new Windows pseudo-console with the given dimensions.
func startPty(argv []string, dir string, env []string, rows, cols int) (*ptyProc, error) {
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
	if err := windows.CreatePseudoConsole(windows.Coord{X: int16(cols), Y: int16(rows)}, inRead, outWrite, 0, &console); err != nil {
		for _, h := range []windows.Handle{inRead, inWrite, outRead, outWrite} {
			windows.CloseHandle(h)
		}
		return nil, err
	}
	windows.CloseHandle(inRead)
	windows.CloseHandle(outWrite)
	p := &ptyProc{console: console, in: os.NewFile(uintptr(inWrite), "conpty-in"), out: os.NewFile(uintptr(outRead), "conpty-out"), done: make(chan struct{})}
	if err := p.spawn(argv, dir, env); err != nil {
		windows.ClosePseudoConsole(console)
		p.in.Close()
		p.out.Close()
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
	}()
	return p, nil
}

// spawn starts the process suspended, assigns it to a job object (trees_windows.go) so all descendants are tracked, and resumes it.
func (p *ptyProc) spawn(argv []string, dir string, env []string) error {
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
	job, err := jobFor(pi.Process)
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		if job != 0 {
			windows.CloseHandle(job)
		}
		windows.TerminateProcess(pi.Process, 1)
		windows.CloseHandle(pi.Process)
		return err
	}
	p.process, p.pid, p.born = pi.Process, int(pi.ProcessId), bornOf(pi.Process)
	if err == nil {
		var root windows.Handle
		if root, err = windows.OpenProcess(rootAccess, false, uint32(p.pid)); err == nil {
			keepTree(p.pid, &tree{job: job, root: root, born: p.born})
			return nil
		}
		windows.CloseHandle(job)
	}
	log.Debug().Int("pid", p.pid).Err(err).Msg("Command has no separate job object; only known descendants will be terminated on exit")
	return nil
}

func (p *ptyProc) Pid() int { return p.pid }

func (p *ptyProc) Read(buf []byte) (int, error) {
	n, err := p.out.Read(buf)
	if err != nil {
		return n, io.EOF
	}
	return n, nil
}

// ReadWithin polls the ConPTY output pipe without blocking indefinitely after child exit, waiting up to timeout when positive.
func (p *ptyProc) ReadWithin(buf []byte, timeout time.Duration) (int, bool, error) {
	p.mu.Lock()
	out := p.out
	closed := p.closed
	p.mu.Unlock()
	if closed || out == nil {
		return 0, false, io.EOF
	}
	if timeout <= 0 {
		n, ready, err := readChunk(out, buf, 50*time.Millisecond)
		if err != nil {
			return n, ready, io.EOF
		}
		return n, ready, nil
	}
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, false, nil
		}
		n, ready, err := readChunk(out, buf, min(remaining, 50*time.Millisecond))
		if err != nil {
			return n, ready, io.EOF
		}
		if ready {
			return n, true, nil
		}
	}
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
	if p.out != nil {
		p.out.Close()
		p.out = nil
	}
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
