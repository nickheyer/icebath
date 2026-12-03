package terminal

import "github.com/nickheyer/icebath/v2/pkg/proc"

// Whether two start times name the same incarnation of a process
func SameStart(recorded, current int64) bool { return proc.SameStart(recorded, current) }

// Start time of a process as its system reads it, which tells it from a later process given the same pid
func StartTime(pid int) (int64, bool) { return proc.StartTime(pid) }

// Whether the process exists, though it may be a zombie
func Running(pid int) bool { return proc.Running(pid) }

// Whether the process exited and waits for its parent to reap it
func zombie(pid int) bool { return proc.Zombie(pid) }

// Whether the process runs and is no zombie, and its start time with whether that could be read
func standing(pid int) (bool, int64, bool) { return proc.Standing(pid) }

// Whether the process runs and is no zombie
func alive(pid int) bool {
	return pid > 0 && Running(pid) && !zombie(pid)
}

// Whether the process is alive and is still the one that started then, a missing start time standing for any
func ours(pid int, start int64) bool {
	if !alive(pid) {
		return false
	}
	if start == 0 {
		return true
	}
	current, ok := StartTime(pid)
	return ok && current == start
}
