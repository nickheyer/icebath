//go:build !windows

package sessions

import (
	"errors"
	"math"
	"os"
	"sync"
	"syscall"
	"time"
)

// Number of descriptors reserved below the process soft open-file limit for sockets, pipes, and logs, and cache TTL for open FD counts.
const (
	fdReserve = 64
	fdFresh   = 250 * time.Millisecond
)

// fdCount caches the latest open descriptor count (-1 when counting ran out of descriptors, known=false if unmeasurable).
var fdCount = struct {
	sync.Mutex
	at    time.Time
	open  int
	known bool
}{}

// fdRoom reports whether sufficient descriptor headroom remains below the soft limit to open another reader.
// Fails open when the system exposes no measurable limit or count, and fails closed if counting itself hit EMFILE.
func fdRoom() bool {
	limit, ok := fdLimit()
	if !ok {
		return true
	}
	open, known := openDescriptors()
	return fdSpare(limit, open, known)
}

// fdSpare returns whether at least fdReserve descriptors remain available below limit (failing open when unknown, closed when open == -1).
func fdSpare(limit uint64, open int, known bool) bool {
	if !known {
		return true
	}
	return open >= 0 && limit > uint64(open) && limit-uint64(open) > fdReserve
}

// fdLimit returns the process soft open-file limit, or false if unavailable or effectively unlimited.
func fdLimit() (uint64, bool) {
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		return 0, false
	}
	soft := uint64(limit.Cur)
	if soft == 0 || soft >= math.MaxInt32 {
		return 0, false
	}
	return soft, true
}

// openDescriptors returns the cached or refreshed open file descriptor count for the current process.
func openDescriptors() (int, bool) {
	fdCount.Lock()
	defer fdCount.Unlock()
	if now := time.Now(); fdCount.at.IsZero() || now.Sub(fdCount.at) >= fdFresh {
		fdCount.open, fdCount.known = countDescriptors()
		fdCount.at = now
	}
	return fdCount.open, fdCount.known
}

// countDescriptors counts open file descriptors via /proc/self/fd or /dev/fd (returning -1 on EMFILE/ENFILE, or false if unavailable).
func countDescriptors() (int, bool) {
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		folder, err := os.Open(dir)
		if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
			return -1, true
		}
		if err != nil {
			continue
		}
		names, err := folder.Readdirnames(-1)
		folder.Close()
		if err != nil {
			continue
		}
		return len(names), true
	}
	return 0, false
}
