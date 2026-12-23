package terminal

import "github.com/lotekrelay/icebath/v2/pkg/proc"

// SameStart reports whether two start times identify the same process instance.
func SameStart(recorded, current int64) bool { return proc.SameStart(recorded, current) }

// StartTime returns the OS process start timestamp for pid.
func StartTime(pid int) (int64, bool) { return proc.StartTime(pid) }

// Running reports whether pid exists (including zombies).
func Running(pid int) bool { return proc.Running(pid) }

// zombie reports whether pid has exited and is awaiting reaping.
func zombie(pid int) bool { return proc.Zombie(pid) }

// standing reports whether pid is alive (non-zombie), along with its start time.
func standing(pid int) (bool, int64, bool) { return proc.Standing(pid) }

// alive reports whether pid is running and not a zombie.
func alive(pid int) bool {
	return pid > 0 && Running(pid) && !zombie(pid)
}

// ours reports whether pid is alive and matches start (or any process if start is 0).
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
