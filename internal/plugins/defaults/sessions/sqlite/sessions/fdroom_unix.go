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

// How many descriptors the readers leave free below the process's limit on open files, for everything else the process opens, such as
// network connections, pipes and logs, and how long one count of the open descriptors serves before it is taken again
const (
	fdReserve = 64
	fdFresh   = 250 * time.Millisecond
)

// fdCount is the last count of the descriptors this process has open: when it was taken, and the count, which is -1 when the count found
// no descriptor free for itself. known is false when the system gave no way to count
var fdCount = struct {
	sync.Mutex
	at    time.Time
	open  int
	known bool
}{}

// fdRoom reports whether the process can spare a descriptor for another reader: more than fdReserve descriptors stay free below its soft
// limit on open files. A limit the system does not report or sets too high to reach, and a count the system gives no way to take, leave
// the readers free to open, since refusing every reader on a guess would stall the store. A count that found no descriptor free refuses
func fdRoom() bool {
	limit, ok := fdLimit()
	if !ok {
		return true
	}
	open, known := openDescriptors()
	return fdSpare(limit, open, known)
}

// fdSpare reports whether more than fdReserve descriptors stay free below limit with open of them in use. An unknown count leaves room,
// and a count of -1, which found no descriptor free, leaves none
func fdSpare(limit uint64, open int, known bool) bool {
	if !known {
		return true
	}
	return open >= 0 && limit > uint64(open) && limit-uint64(open) > fdReserve
}

// fdLimit returns the soft limit on the files this process may have open, and false when the system does not report it or reports a
// limit too high to reach, the way it reports no limit at all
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

// openDescriptors returns the number of descriptors this process has open, counted again once the last count is older than fdFresh, so
// a burst of reader opens lists the descriptors once
func openDescriptors() (int, bool) {
	fdCount.Lock()
	defer fdCount.Unlock()
	if now := time.Now(); fdCount.at.IsZero() || now.Sub(fdCount.at) >= fdFresh {
		fdCount.open, fdCount.known = countDescriptors()
		fdCount.at = now
	}
	return fdCount.open, fdCount.known
}

// countDescriptors counts the descriptors this process has open from the folder that lists them: /proc/self/fd on Linux, /dev/fd on
// macOS and the BSDs. The count includes the descriptor of the listing itself. It returns -1 when the listing found no descriptor free
// to open the folder, and false when no such folder can be read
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
