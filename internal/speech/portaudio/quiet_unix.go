//go:build unix

package portaudio

import (
	"bufio"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/lotekrelay/icebath/v2/internal/speech/native"
)

// stderrRoute redirects C stderr to the debug log via an unclosed pipe.
type stderrRoute struct {
	slot  unsafe.Pointer
	log   uintptr
	flush func(file uintptr) int32
}

// route initializes stderr redirection once, or returns nil if stderr is read-only or unavailable.
var route = sync.OnceValue(func() *stderrRoute {
	var slot unsafe.Pointer
	for _, name := range []string{"stderr", "__stderrp"} {
		if addr, err := native.Lookup(name); err == nil {
			slot = *(*unsafe.Pointer)(unsafe.Pointer(&addr))
			break
		}
	}
	if slot == nil || !storeSlot(slot, *(*uintptr)(slot)) {
		return nil
	}
	var (
		fdopen  func(fd int32, mode string) uintptr
		setvbuf func(file, buf uintptr, mode int32, size uintptr) int32
		flush   func(file uintptr) int32
	)
	for _, fn := range []struct {
		fptr any
		name string
	}{{&fdopen, "fdopen"}, {&setvbuf, "setvbuf"}, {&flush, "fflush"}} {
		addr, err := native.Lookup(fn.name)
		if err != nil {
			return nil
		}
		native.RegisterFunc(fn.fptr, addr)
	}
	var fds [2]int
	syscall.ForkLock.RLock()
	err := syscall.Pipe(fds[:])
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil
	}
	file := fdopen(int32(fds[1]), "w")
	if file == 0 {
		syscall.Close(fds[0])
		syscall.Close(fds[1])
		return nil
	}
	setvbuf(file, 0, unbuffered(), 0)
	syscall.SetNonblock(fds[0], true)
	go drain(os.NewFile(uintptr(fds[0]), "portaudio stderr"))
	return &stderrRoute{slot: slot, log: file, flush: flush}
})

// unbuffered returns the platform-specific libc _IONBF constant.
func unbuffered() int32 {
	switch runtime.GOOS {
	case "aix", "illumos", "solaris":
		return 4
	}
	return 2
}

// storeSlot writes v to slot, returning false if the target memory is read-only.
func storeSlot(slot unsafe.Pointer, v uintptr) (ok bool) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	*(*uintptr)(slot) = v
	return true
}

func drain(r *os.File) {
	defer r.Close()
	lines := bufio.NewReader(r)
	for {
		line, err := lines.ReadString('\n')
		if line != "" {
			logNative("stderr", strings.TrimRight(line, "\r\n"))
		}
		if err != nil {
			return
		}
	}
}

var window struct {
	mu    sync.Mutex
	depth int
	saved uintptr
}

// quietly redirects C stderr into the debug log around call when no native log hook is active.
func quietly(call func()) {
	r := route()
	if ownHooked.Load() || r == nil {
		call()
		return
	}
	window.mu.Lock()
	if window.depth == 0 {
		window.saved = *(*uintptr)(r.slot)
		storeSlot(r.slot, r.log)
	}
	window.depth++
	window.mu.Unlock()
	defer func() {
		window.mu.Lock()
		if window.depth--; window.depth == 0 {
			storeSlot(r.slot, window.saved)
			r.flush(r.log)
		}
		window.mu.Unlock()
	}()
	call()
}
