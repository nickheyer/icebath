//go:build linux

package proc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Interval to recheck exited orphans that were still tracked by Go when first seen.
const reapEvery = 5 * time.Second

// Poll interval and final SIGKILL wait duration during Sweep.
const (
	sweepPoll = 50 * time.Millisecond
	killWait  = time.Second
)

var errUnkept = errors.New("cannot enable child subreaper: initial OS thread is not reserved by Main")

// Tracks orphan collection mode, count, and the dispatch channel for the initial OS thread.
var reaper struct {
	mu     sync.Mutex
	as     Reaping
	reaped int64
	work   chan func()
	done   chan struct{}
}

// State owned exclusively by the initial OS thread.
var first struct {
	ended chan os.Signal
	held  bool
}

// Hold keeps the calling goroutine on the OS thread it runs on until the function it returns is called. Main reserves the initial OS
// thread only when its caller runs on it, so a program calls Hold first in its main function, which Go starts on that thread, and
// nothing the program does before Main moves the goroutine to another thread. Importing this package locks nothing: a program that
// never calls Hold or Main keeps its main goroutine as it is.
func Hold() (release func()) {
	runtime.LockOSThread()
	return runtime.UnlockOSThread
}

// Main runs program on a worker goroutine while reserving the initial OS thread for orphan collection, when its caller runs on that
// thread (Hold). The thread group leader receives the reparented orphans, and program runs on another goroutine so the children it
// spawns belong to other threads.
func Main(program func()) {
	done := make(chan struct{})
	// The calling goroutine stays on the thread it is found on below while Main runs.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Without running on the thread group leader, orphan wait calls could steal awaited children.
	if unix.Gettid() != unix.Getpid() {
		go func() {
			defer close(done)
			program()
		}()
		<-done
		return
	}
	work := make(chan func())
	stopping := make(chan struct{})
	reaper.mu.Lock()
	reaper.work = work
	reaper.done = stopping
	reaper.mu.Unlock()
	if unix.Getpid() == 1 {
		begin(First)
	}
	go func() {
		defer close(done)
		program()
	}()
	// Run collection passes on SIGCHLD, and poll periodically only while a tracked orphan remains.
	var again *time.Timer
	for {
		var tick <-chan time.Time
		switch {
		case first.held && again == nil:
			again = time.NewTimer(reapEvery)
			tick = again.C
		case first.held:
			tick = again.C
		case again != nil:
			again.Stop()
			again = nil
		}
		select {
		case <-done:
			reaper.mu.Lock()
			reaper.work = nil
			reaper.done = nil
			reaper.mu.Unlock()
			close(stopping)
			if first.ended != nil {
				pass()
			}
			return
		case job := <-work:
			job()
		case <-first.ended:
			pass()
		case <-tick:
			again = nil
			pass()
		}
	}
}

// begin enables orphan collection on the initial OS thread and runs an initial pass.
func begin(as Reaping) {
	reaper.mu.Lock()
	reaper.as = as
	reaper.mu.Unlock()
	if first.ended != nil {
		return
	}
	first.ended = make(chan os.Signal, 1)
	signal.Notify(first.ended, unix.SIGCHLD)
	pass()
}

// onFirst runs job synchronously on the initial OS thread, returning false if Main is not active.
func onFirst(job func()) bool {
	reaper.mu.Lock()
	work, done := reaper.work, reaper.done
	reaper.mu.Unlock()
	if work == nil {
		return false
	}
	finished := make(chan struct{})
	select {
	case work <- func() {
		defer close(finished)
		job()
	}:
		<-finished
		return true
	case <-done:
		return false
	}
}

// Adopt enables PR_SET_CHILD_SUBREAPER if not already active (or PID 1) and starts collecting orphans.
func Adopt() (Reaping, error) {
	reaper.mu.Lock()
	as, kept := reaper.as, reaper.work != nil
	reaper.mu.Unlock()
	switch {
	case as != Unadopted:
		return as, nil
	case !kept:
		return Unadopted, errUnkept
	}
	var got Reaping
	var prctlErr error
	// Enable PR_SET_CHILD_SUBREAPER on the initial thread right before begin so a failing onFirst never leaves subreaper active.
	if !onFirst(func() {
		reaper.mu.Lock()
		cur := reaper.as
		reaper.mu.Unlock()
		if cur != Unadopted {
			got = cur
			return
		}
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			prctlErr = fmt.Errorf("cannot enable child subreaper: %w", err)
			return
		}
		begin(Adopting)
		got = Adopting
	}) {
		return Unadopted, errUnkept
	}
	if prctlErr != nil {
		return Unadopted, prctlErr
	}
	return got, nil
}

// Adopted returns the active orphan collection mode and the total number of orphans collected.
func Adopted() (Reaping, int64) {
	reaper.mu.Lock()
	defer reaper.mu.Unlock()
	return reaper.as, reaper.reaped
}

// pass waits on zombie children of the initial thread (__WNOTHREAD), skipping any still awaited by the program.
func pass() {
	var held map[int]bool
	var reaped int64
	first.held = false
	for _, pid := range orphans() {
		if !zombie(pid) {
			continue
		}
		if held == nil {
			held = holding()
		}
		if held[pid] {
			first.held = true
			continue
		}
		var status unix.WaitStatus
		if got, err := unix.Wait4(pid, &status, unix.WNOHANG|unix.WNOTHREAD, nil); err == nil && got == pid {
			reaped++
		}
	}
	if reaped > 0 {
		reaper.mu.Lock()
		reaper.reaped += reaped
		reaper.mu.Unlock()
	}
}

// orphans returns child PIDs of the initial thread using /proc/<pid>/task/<pid>/children or a /proc scan fallback.
func orphans() []int {
	self := unix.Getpid()
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", self, self)); err == nil {
		var out []int
		for _, field := range strings.Fields(string(data)) {
			if pid, err := strconv.Atoi(field); err == nil && pid > 0 {
				out = append(out, pid)
			}
		}
		return out
	}
	parent := strconv.Itoa(self)
	var out []int
	for _, pid := range processes() {
		if fields := stat(pid); len(fields) > 1 && fields[1] == parent && own(pid) {
			out = append(out, pid)
		}
	}
	return out
}

// own checks without consuming exit status whether pid is a child of the calling thread.
func own(pid int) bool {
	var info unix.Siginfo
	return unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT|unix.WNOTHREAD, nil) == nil
}

// processes lists all PIDs in /proc except the current process.
func processes() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := unix.Getpid()
	var out []int
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid > 0 && pid != self {
			out = append(out, pid)
		}
	}
	return out
}

// stat returns the whitespace-separated fields of /proc/<pid>/stat after the command name.
func stat(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return nil
	}
	return strings.Fields(string(data[end+1:]))
}

// Unreaped counts zombie child processes with the given parent PID.
func Unreaped(parent int) int {
	count := 0
	want := strconv.Itoa(parent)
	for _, pid := range processes() {
		if fields := stat(pid); len(fields) > 1 && fields[0] == "Z" && fields[1] == want {
			count++
		}
	}
	return count
}

// Command reads the process name from /proc/<pid>/comm, or "" on error.
func Command(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// zombie reports whether pid is in the Z (zombie) state.
func zombie(pid int) bool {
	fields := stat(pid)
	return len(fields) > 0 && fields[0] == "Z"
}

// living reports whether pid is alive and can be signaled by this process.
func living(pid int) bool {
	fields := stat(pid)
	return len(fields) > 0 && fields[0] != "Z" && fields[0] != "X" && unix.Kill(pid, 0) == nil
}

// holding returns PIDs currently tracked by open pidfds or blocked wait4/waitid syscalls.
func holding() map[int]bool {
	held := map[int]bool{}
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		for _, entry := range entries {
			if link, err := os.Readlink("/proc/self/fd/" + entry.Name()); err != nil || link != "anon_inode:[pidfd]" {
				continue
			}
			info, err := os.ReadFile("/proc/self/fdinfo/" + entry.Name())
			if err != nil {
				continue
			}
			for line := range strings.Lines(string(info)) {
				if value, ok := strings.CutPrefix(line, "Pid:"); ok {
					if pid, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && pid > 0 {
						held[pid] = true
					}
				}
			}
		}
	}
	if tasks, err := os.ReadDir("/proc/self/task"); err == nil {
		for _, task := range tasks {
			if pid, ok := awaited(task.Name()); ok {
				held[pid] = true
			}
		}
	}
	return held
}

// awaited inspects /proc/self/task/<tid>/syscall to find a PID being waited on via wait4 or waitid.
func awaited(tid string) (int, bool) {
	data, err := os.ReadFile("/proc/self/task/" + tid + "/syscall")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) < 3 {
		return 0, false
	}
	number, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, false
	}
	// Syscall arguments are hex words; idtype and pid are 32-bit values.
	argument := func(i int) int64 {
		value, err := strconv.ParseUint(strings.TrimPrefix(fields[i], "0x"), 16, 64)
		if err != nil {
			return -1
		}
		return int64(int32(value))
	}
	switch number {
	case unix.SYS_WAIT4:
		if pid := argument(1); pid > 0 {
			return int(pid), true
		}
	case unix.SYS_WAITID:
		if argument(1) == unix.P_PID {
			if pid := argument(2); pid > 0 {
				return int(pid), true
			}
		}
	}
	return 0, false
}

// Sweep terminates remaining orphaned processes (or all container processes for PID 1) with SIGTERM+SIGCONT,
// waiting up to grace before sending SIGKILL, and returns the count signaled.
func Sweep(grace time.Duration) int {
	reaper.mu.Lock()
	as := reaper.as
	reaper.mu.Unlock()
	if as == Unadopted {
		return 0
	}
	end := &ending{as: as, told: map[int]bool{}}
	step := func(sig unix.Signal) int {
		left := 0
		onFirst(func() {
			pass()
			left = end.signal(sig)
		})
		return left
	}
	left := step(unix.SIGTERM)
	for deadline := time.Now().Add(grace); left > 0 && time.Now().Before(deadline); left = step(unix.SIGTERM) {
		time.Sleep(sweepPoll)
	}
	if left > 0 {
		left = step(unix.SIGKILL)
		for deadline := time.Now().Add(killWait); left > 0 && time.Now().Before(deadline); left = step(unix.SIGKILL) {
			time.Sleep(sweepPoll)
		}
	}
	if end.everyone > 0 {
		return end.everyone
	}
	return len(end.told)
}

// ending tracks processes signaled during Sweep.
type ending struct {
	as Reaping
	// Orphan PIDs already sent SIGTERM in subreaper mode.
	told map[int]bool
	// Total live processes seen when PID 1 broadcast SIGTERM, or 0 before sending.
	everyone int
}

// signal sends sig to remaining targets on the initial thread and returns the count still alive.
func (e *ending) signal(sig unix.Signal) int {
	if e.as == First {
		left := 0
		for _, pid := range processes() {
			if living(pid) {
				left++
			}
		}
		if left > 0 && (sig == unix.SIGKILL || e.everyone == 0) {
			unix.Kill(-1, sig)
			if sig == unix.SIGTERM {
				unix.Kill(-1, unix.SIGCONT)
				e.everyone = left
			}
		}
		return left
	}
	left := 0
	for _, pid := range orphans() {
		if !living(pid) {
			continue
		}
		left++
		if sig == unix.SIGKILL || !e.told[pid] {
			unix.Kill(pid, sig)
			if sig == unix.SIGTERM {
				unix.Kill(pid, unix.SIGCONT)
			}
			e.told[pid] = true
		}
	}
	return left
}
