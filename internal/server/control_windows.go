//go:build windows

package server

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// pipeInstances is how many pipe instances listen at once, so a handler that dials this same pipe never waits on itself.
const pipeInstances = 8

// Named-pipe flags missing from x/sys.
const (
	pipeAccessDuplex          = 0x3
	pipeRejectRemoteClients   = 0x8
	fileFlagFirstPipeInstance = 0x00080000
	securitySQOSPresent       = 0x00100000
	securityIdentification    = 0x00010000
	errorSemTimeout           = windows.Errno(121)
)

var (
	advapi32Control             = windows.NewLazySystemDLL("advapi32.dll")
	impersonateNamedPipeClient  = advapi32Control.NewProc("ImpersonateNamedPipeClient")
	kernel32Control             = windows.NewLazySystemDLL("kernel32.dll")
	getNamedPipeServerSessionID = kernel32Control.NewProc("GetNamedPipeServerSessionId")
	waitNamedPipe               = kernel32Control.NewProc("WaitNamedPipeW")
)

// pipeName returns the settings folder's control pipe.
func pipeName(dir string) string {
	return `\\.\pipe\icebath-` + controlName(dir)
}

// tokenSID returns the string SID of a token's user.
func tokenSID(token windows.Token) (string, bool) {
	user, err := token.GetTokenUser()
	if err != nil {
		return "", false
	}
	return user.User.Sid.String(), true
}

// processToken opens pid's token for querying and passes it to read.
func processToken(pid uint32, read func(windows.Token)) bool {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer token.Close()
	read(token)
	return true
}

// processSID returns the SID of the account pid runs as.
func processSID(pid uint32) (string, bool) {
	var sid string
	var ok bool
	processToken(pid, func(token windows.Token) { sid, ok = tokenSID(token) })
	return sid, ok
}

// processElevated returns whether pid's token is elevated, or nil when it cannot be opened.
func processElevated(pid uint32) *bool {
	var elevated bool
	if !processToken(pid, func(token windows.Token) { elevated = token.IsElevated() }) {
		return nil
	}
	return &elevated
}

// sessionOf returns the logon session of pid.
func sessionOf(pid uint32) session {
	var id uint32
	if windows.ProcessIdToSessionId(pid, &id) != nil {
		return session{}
	}
	return session{id: id, known: true}
}

// ownerFacts probes this process and pid for the boundaries that refuse a same-account client.
func ownerFacts(pid int) (own, owner session, ownElevated bool, ownerElevated *bool, ok bool) {
	return sessionOf(windows.GetCurrentProcessId()), sessionOf(uint32(pid)), windows.GetCurrentProcessToken().IsElevated(),
		processElevated(uint32(pid)), true
}

// pipe performs overlapped I/O on a pipe handle with a deadline, ending early when stop is signaled.
type pipe struct {
	handle, stop windows.Handle
	deadline     time.Time
	// tainted is set when the thread could not stop impersonating a client, so the instance must end.
	tainted bool
	// server is set for a listening instance, whose Close drains the client instead of closing the handle.
	server bool
}

// wait completes one overlapped operation, cancelling it on deadline or stop.
func (p *pipe) wait(ov *windows.Overlapped) (uint32, error) {
	wait := uint32(windows.INFINITE)
	if !p.deadline.IsZero() {
		left := time.Until(p.deadline)
		if left <= 0 {
			left = time.Millisecond
		}
		wait = uint32(min(left.Milliseconds()+1, 1<<31))
	}
	event, err := windows.WaitForMultipleObjects([]windows.Handle{ov.HEvent, p.stop}, false, wait)
	var n uint32
	if event != windows.WAIT_OBJECT_0 {
		// Cancel the native operation and reap its completion before the buffer and OVERLAPPED are released.
		windows.CancelIoEx(p.handle, ov)
		windows.GetOverlappedResult(p.handle, ov, &n, true)
		switch {
		case err != nil:
			return 0, err
		case event == uint32(windows.WAIT_TIMEOUT):
			return 0, os.ErrDeadlineExceeded
		}
		return 0, net.ErrClosed
	}
	err = windows.GetOverlappedResult(p.handle, ov, &n, false)
	return n, err
}

// overlapped runs one overlapped call with a fresh event.
func (p *pipe) overlapped(start func(*windows.Overlapped) error) (uint32, error) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(event)
	ov := &windows.Overlapped{HEvent: event}
	if err := start(ov); err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return 0, err
	}
	return p.wait(ov)
}

func (p *pipe) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	n, err := p.overlapped(func(ov *windows.Overlapped) error { return windows.ReadFile(p.handle, b, nil, ov) })
	switch {
	case errors.Is(err, windows.ERROR_BROKEN_PIPE), errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED), err == nil && n == 0:
		return 0, io.EOF
	}
	return int(n), err
}

func (p *pipe) Write(b []byte) (int, error) {
	written := 0
	for written < len(b) {
		n, err := p.overlapped(func(ov *windows.Overlapped) error { return windows.WriteFile(p.handle, b[written:], nil, ov) })
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrClosedPipe
		}
		written += int(n)
	}
	return written, nil
}

// Close drains a listening instance until the client closes, since disconnecting discards output the client has not read yet. A
// client handle is closed by its owner.
func (p *pipe) Close() error {
	if p.server {
		buf := make([]byte, 512)
		for {
			if _, err := p.Read(buf); err != nil {
				return nil
			}
		}
	}
	return nil
}

// accept waits for a client on a listening instance, returning false when the server stops.
func (p *pipe) accept() (bool, error) {
	p.deadline = time.Time{}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(event)
	ov := &windows.Overlapped{HEvent: event}
	err = windows.ConnectNamedPipe(p.handle, ov)
	switch {
	case err == nil, errors.Is(err, windows.ERROR_PIPE_CONNECTED), errors.Is(err, windows.ERROR_NO_DATA):
		return true, nil
	case !errors.Is(err, windows.ERROR_IO_PENDING):
		return false, err
	}
	_, err = p.wait(ov)
	switch {
	case err == nil, errors.Is(err, windows.ERROR_NO_DATA):
		// A client that came and went is served and fails fast, which recycles the instance.
		return true, nil
	case errors.Is(err, net.ErrClosed):
		return false, err
	}
	return false, err
}

// subject returns sid:<SID> for a client running as this account. It reads the identification token the client's open captured, so
// it still answers after a short-lived client exits, and falls back to the client process. Windows allows it only after data was read.
func (p *pipe) subject(own string) string {
	sid, ok := p.impersonated()
	if !ok && !p.tainted {
		var pid uint32
		if windows.GetNamedPipeClientProcessId(p.handle, &pid) == nil {
			sid, ok = processSID(pid)
		}
	}
	if !ok || sid != own {
		return ""
	}
	return "sid:" + sid
}

// peer returns the verified identity of the client and the process Windows recorded for its end of the pipe.
func (p *pipe) peer(own string) Peer {
	subject := p.subject(own)
	if subject == "" {
		return Peer{}
	}
	var pid uint32
	if windows.GetNamedPipeClientProcessId(p.handle, &pid) != nil {
		pid = 0
	}
	return Peer{Subject: subject, PID: int(pid)}
}

// impersonated reads the client's SID by impersonating it on a locked thread. When the thread cannot stop impersonating, it stays
// locked and tainted so it ends with its instance instead of serving anyone else.
func (p *pipe) impersonated() (string, bool) {
	runtime.LockOSThread()
	if done, _, _ := impersonateNamedPipeClient.Call(uintptr(p.handle)); done == 0 {
		runtime.UnlockOSThread()
		return "", false
	}
	var token windows.Token
	thread, _ := windows.GetCurrentThread()
	// The access check runs against this server's own token, not the client's.
	opened := windows.OpenThreadToken(thread, windows.TOKEN_QUERY, true, &token) == nil
	if windows.RevertToSelf() != nil {
		p.tainted = true
		if opened {
			token.Close()
		}
		return "", false
	}
	runtime.UnlockOSThread()
	if !opened {
		return "", false
	}
	defer token.Close()
	return tokenSID(token)
}

// createPipe creates one listening instance with a protected DACL granting exactly this account.
func createPipe(name string, attributes *windows.SecurityAttributes, first bool) (windows.Handle, error) {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	mode := uint32(pipeAccessDuplex | windows.FILE_FLAG_OVERLAPPED)
	if first {
		mode |= fileFlagFirstPipeInstance
	}
	return windows.CreateNamedPipe(path, mode, windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|pipeRejectRemoteClients,
		pipeInstances, 64<<10, 64<<10, 2000, attributes)
}

// listenControl creates the settings folder's control pipe and serves each connection with serve until ctx ends or the returned
// function runs. When serve reports release, every other instance ends and then the answering one closes its handle without
// disconnecting, so the client still reads the answer and then the end of the pipe, which comes once no instance is left and the name
// is free. A named pipe exists only while a process holds an instance of it open, so the control channel leaves nothing on disk when
// the server stops or its process ends however it ends: Windows has no fallback folder, nothing to remove and nothing to sweep, where
// the unix systems keep the socket of a long settings folder path in a fallback folder (control_unix.go).
func listenControl(ctx context.Context, dir string, serve func(io.ReadWriter, func(time.Time), func() Peer) bool) (func(), error) {
	own, ok := tokenSID(windows.GetCurrentProcessToken())
	if !ok {
		return nil, errors.New("The account of this process could not be read, so the control channel was not opened.")
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + own + ")")
	if err != nil {
		return nil, err
	}
	attributes := &windows.SecurityAttributes{SecurityDescriptor: descriptor}
	attributes.Length = uint32(unsafe.Sizeof(*attributes))
	name := pipeName(dir)
	first, err := createPipe(name, attributes, true)
	switch {
	case errors.Is(err, windows.ERROR_ACCESS_DENIED), errors.Is(err, windows.ERROR_PIPE_BUSY):
		return nil, ErrControlConflict
	case err != nil:
		return nil, err
	}
	stopEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(first)
		return nil, err
	}
	handles := []windows.Handle{first}
	for range pipeInstances - 1 {
		handle, err := createPipe(name, attributes, false)
		if err != nil {
			break
		}
		handles = append(handles, handle)
	}
	var group sync.WaitGroup
	// ended[i] is closed once instance i closed its handle, and releasing is set once an instance hands the pipe over.
	ended := make([]chan struct{}, len(handles))
	var releasing atomic.Bool
	for i := range ended {
		ended[i] = make(chan struct{})
	}
	for i, handle := range handles {
		group.Go(func() {
			p := &pipe{handle: handle, stop: stopEvent, server: true}
			defer close(ended[i])
			defer windows.CloseHandle(handle)
			for {
				connected, err := p.accept()
				if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
					return
				}
				if connected {
					if serve(p, func(at time.Time) { p.deadline = at }, func() Peer { return p.peer(own) }) {
						windows.SetEvent(stopEvent)
						// Only the first instance to release waits for the others, so two releases at once never wait on each other.
						if releasing.CompareAndSwap(false, true) {
							for other, done := range ended {
								if other != i {
									<-done
								}
							}
						}
						return
					}
					p.Close()
				}
				windows.DisconnectNamedPipe(handle)
				if p.tainted {
					return
				}
				if !connected {
					// Back off briefly on accept failures so a broken instance does not spin.
					if event, _ := windows.WaitForSingleObject(stopEvent, 100); event == windows.WAIT_OBJECT_0 {
						return
					}
				}
			}
		})
	}
	stop := sync.OnceFunc(func() {
		windows.SetEvent(stopEvent)
		group.Wait()
		windows.CloseHandle(stopEvent)
	})
	context.AfterFunc(ctx, stop)
	return stop, nil
}

// dialControl sends line to the settings folder's control pipe after verifying its server, and returns the response line. With released
// set it then waits, within ctx, for the server to close the pipe.
func dialControl(ctx context.Context, dir string, line []byte, released bool) ([]byte, error) {
	path, err := windows.UTF16PtrFromString(pipeName(dir))
	if err != nil {
		return nil, err
	}
	var handle windows.Handle
	for {
		// The server may read, never act as, this client's token, captured now, so it can identify this client even after it exits.
		handle, err = windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|securitySQOSPresent|securityIdentification, 0)
		if err == nil {
			break
		}
		switch {
		case errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
			return nil, ErrControlAbsent
		case errors.Is(err, windows.ERROR_ACCESS_DENIED):
			return nil, ErrControlInaccessible
		case !errors.Is(err, windows.ERROR_PIPE_BUSY):
			return nil, err
		}
		left := time.Second
		if deadline, ok := ctx.Deadline(); ok {
			left = time.Until(deadline)
		}
		if left <= 0 || ctx.Err() != nil {
			return nil, context.DeadlineExceeded
		}
		if done, _, failed := waitNamedPipe.Call(uintptr(unsafe.Pointer(path)), uintptr(left.Milliseconds()+1)); done == 0 &&
			errors.Is(failed, errorSemTimeout) {
			return nil, context.DeadlineExceeded
		}
	}
	defer windows.CloseHandle(handle)
	if _, err := serverSubject(handle); err != nil {
		return nil, err
	}
	stopEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(stopEvent)
	signaled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		windows.SetEvent(stopEvent)
		close(signaled)
	})
	// Close the event only after the context callback can no longer signal it.
	defer func() {
		if !stop() {
			<-signaled
		}
	}()
	p := &pipe{handle: handle, stop: stopEvent}
	if deadline, ok := ctx.Deadline(); ok {
		p.deadline = deadline
	}
	if _, err := p.Write(line); err != nil {
		return nil, err
	}
	reply, err := readLine(p, controlResponseMost)
	if err != nil || !released {
		return reply, err
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(p, controlResponseMost)); err != nil {
		return nil, err
	}
	return reply, nil
}

// serverSubject reads the Win32 facts about the pipe's server and judges whether this client may talk to it.
func serverSubject(handle windows.Handle) (string, error) {
	var pid uint32
	if windows.GetNamedPipeServerProcessId(handle, &pid) != nil {
		return "", errors.New("The control channel peer could not be identified.")
	}
	own, ok := tokenSID(windows.GetCurrentProcessToken())
	if !ok {
		return "", errors.New("The account of this process could not be read.")
	}
	facts := pipeFacts{ownSID: own, pid: int(pid), ownElevated: windows.GetCurrentProcessToken().IsElevated(),
		ownSession: sessionOf(windows.GetCurrentProcessId())}
	if sid, ok := processSID(pid); ok {
		facts.processSID, facts.serverElevated = sid, processElevated(pid)
	}
	facts.owner, facts.aces, facts.pipeRead = pipeSecurity(handle)
	if getNamedPipeServerSessionID.Find() == nil {
		var id uint32
		if done, _, _ := getNamedPipeServerSessionID.Call(uintptr(handle), uintptr(unsafe.Pointer(&id))); done != 0 {
			facts.serverSession = session{id: id, known: true}
		}
	}
	return judgePipeServer(facts)
}

// pipeSecurity reads the pipe object's owner and DACL from the handle. It needs no access to the server process, so it still answers
// when the server is elevated and this client is not. A NULL DACL grants everyone and reads as no entries.
func pipeSecurity(handle windows.Handle) (string, []ace, bool) {
	descriptor, err := windows.GetSecurityInfo(handle, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "", nil, false
	}
	owner, _, err := descriptor.Owner()
	if err != nil || owner == nil {
		return "", nil, false
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return "", nil, false
	}
	var aces []ace
	if dacl != nil {
		for index := range uint32(dacl.AceCount) {
			var entry *windows.ACCESS_ALLOWED_ACE
			if windows.GetAce(dacl, index, &entry) != nil || entry == nil {
				return "", nil, false
			}
			found := ace{kind: entry.Header.AceType}
			// ACCESS_ALLOWED_ACE and ACCESS_DENIED_ACE carry the SID after the header and mask.
			if found.kind == 0 || found.kind == 1 {
				found.sid = (*windows.SID)(unsafe.Pointer(&entry.SidStart)).String()
			}
			aces = append(aces, found)
		}
	}
	return owner.String(), aces, true
}
