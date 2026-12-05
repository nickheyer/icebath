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

// The main goroutine stays on the first thread of the process, the leader of its thread group, which the kernel hands every orphaned
// process to. Main runs the program on another goroutine, so no goroutine that starts a program ever runs there, and every child of that
// thread is an orphan, never a child the program waits for itself
func init() {
	runtime.LockOSThread()
}

// reapEvery is how soon the reaper looks again at an ended orphan the program held, which the program may release unwaited.
const reapEvery = 5 * time.Second

// How often an end of the processes left looks whether they are gone, and how long it waits once it killed them
const (
	sweepPoll = 50 * time.Millisecond
	killWait  = time.Second
)

// Refusal of the reaping by a process whose first thread Main does not keep apart, where a wait could take a child the program waits for
var errUnkept = errors.New("This process can't take up the processes orphaned below it, because its first thread is not kept apart " +
	"for them.")

// The reaper of this process: how it takes up orphans, how many it reaped, and the work handed to the first thread, nil until Main keeps
// that thread apart
var reaper struct {
	mu     sync.Mutex
	as     Reaping
	reaped int64
	work   chan func()
}

// first is the state the first thread alone reads and changes. held is true while the last pass left an ended orphan the program held.
var first struct {
	ended chan os.Signal
	held  bool
}

// Runs the program, keeping the first thread of the process apart for the processes orphaned below it: the first process of a container
// reaps them from its start, any other once Adopt made it their reaper. Returns once the program returned
func Main(program func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		program()
	}()
	// The init of this package kept the main goroutine on the first thread. Were it not there, nothing could be reaped without the risk
	// of taking a child the program waits for, and nothing is
	if unix.Gettid() != unix.Getpid() {
		<-done
		return
	}
	work := make(chan func())
	reaper.mu.Lock()
	reaper.work = work
	reaper.mu.Unlock()
	if unix.Getpid() == 1 {
		begin(First)
	}
	// A SIGCHLD starts each pass, and a timer runs only while a pass left a held orphan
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

// Starts reaping on the first thread as the process takes up orphans the way given, reaping those already handed to it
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

// Runs the job on the first thread between two passes of the reaper and waits for it. false when Main keeps no first thread apart. Never
// called from the first thread itself, which alone runs the jobs
func onFirst(job func()) bool {
	reaper.mu.Lock()
	work := reaper.work
	reaper.mu.Unlock()
	if work == nil {
		return false
	}
	finished := make(chan struct{})
	work <- func() {
		defer close(finished)
		job()
	}
	<-finished
	return true
}

// Makes this process the reaper of its descendants, unless it is the first process of its container already, and reaps what is handed
// to it from now on. How it takes up orphans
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
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return Unadopted, fmt.Errorf("This process can't take up the processes orphaned below it: %w.", err)
	}
	onFirst(func() { begin(Adopting) })
	return Adopting, nil
}

// How this process takes up the processes orphaned below it, and how many it reaped so far
func Adopted() (Reaping, int64) {
	reaper.mu.Lock()
	defer reaper.mu.Unlock()
	return reaper.as, reaper.reaped
}

// Reaps every orphan handed to this process that ended: each child of the first thread that is a zombie, waited for by that thread alone
// (__WNOTHREAD), but one the program may still wait for itself, which is a child it started from a thread that ended since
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

// orphans returns the first thread's children, which are the orphans reparented to this process: the kernel's children list when the
// kernel has that list, otherwise every child process that a check from the first thread finds to be its own. It must be called on the
// first thread.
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

// Whether the process is a child of the calling thread, asked without reaping it: waitid of that pid alone (__WNOTHREAD), not waiting and
// leaving an ended one as it is (WNOHANG, WNOWAIT), fails with ECHILD for a child of another thread
func own(pid int) bool {
	var info unix.Siginfo
	return unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT|unix.WNOTHREAD, nil) == nil
}

// Every process /proc lists but this one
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

// Fields of /proc/<pid>/stat after the name of the command, the state first and the parent second. nil when it can't be read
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

// How many processes whose parent is the one with the pid ended and wait for it to reap them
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

// Name of the program the process with the pid runs, as the system keeps it. Empty when it can't be read
func Command(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Whether the process ended and waits to be reaped
func zombie(pid int) bool {
	fields := stat(pid)
	return len(fields) > 0 && fields[0] == "Z"
}

// Whether the process has not ended and this one may signal it
func living(pid int) bool {
	fields := stat(pid)
	return len(fields) > 0 && fields[0] != "Z" && fields[0] != "X" && unix.Kill(pid, 0) == nil
}

// Pids the program may still wait for itself: those it holds a pidfd of, as Go holds one from the start of a child to the end of its wait,
// and those a thread of it is blocked waiting for by pid, as Go waits where the system gives no pidfds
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

// Pid the thread is blocked waiting for by wait4, or by waitid with P_PID, as /proc tells the system call it is in. false for a thread
// that waits for none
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
	// The arguments are hexadecimal words, of which the id type and the pid are 32 bit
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

// Ends the processes left once the program stopped what it owns: the first process of a container every other process in it at once, a
// subreaper each orphan it took up and each handed to it meanwhile. They are told to end, and to go on if stopped so they hear it, given the
// grace while what is handed over is reaped as it ends, then killed and given a second more. Answers how many were told to end. None for
// a process that takes up nothing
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

// What an end of the processes left told so far
type ending struct {
	as Reaping
	// Orphans of a subreaper told to end, by pid
	told map[int]bool
	// Processes the one TERM of the first process to every process of the container found, zero before it went
	everyone int
}

// Signals what is left, on the first thread between two passes of the reaper, so a pid is signalled only while it is an unreaped child of
// this process or the container is ending: the first process every process of the container at once, a subreaper each orphan it holds,
// TERM once to each with CONT, KILL every time. How many that have not ended are left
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
