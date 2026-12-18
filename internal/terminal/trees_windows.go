//go:build windows

package terminal

import (
	"os"
	"os/exec"
	"sync"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/fence"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Windows tracks process trees (root PIDs from NewSession) keyed by root PID. Each is held by a job object, with an open handle on its
// root process that keeps the id from being reused. A tree is lasting, so what it runs stays when icebath goes, until the supervisor
// owns it: an owned tree ends when the last handle on its job closes. The held map is made by the first tree kept (holdLocked).
var trees struct {
	sync.Mutex
	held map[int]*proc.Tree
}

// groupRoot reports whether cmd starts as a new process group root.
func groupRoot(cmd *exec.Cmd) bool {
	return cmd.SysProcAttr != nil && cmd.SysProcAttr.CreationFlags&windows.CREATE_NEW_PROCESS_GROUP != 0
}

// carry starts cmd via launch because Windows OS skill-lock protection enforces file locks directly on the protected files regardless of caller.
func carry(cmd *exec.Cmd) error { return launch(cmd) }

// launch starts a process group root suspended, puts it in a job object that holds everything it starts, and lets it run.
func launch(cmd *exec.Cmd) error {
	// The operating system holds the locked skills before the command starts, since Windows holds them on the files for every process.
	fence.Hold()
	if !groupRoot(cmd) {
		return cmd.Start()
	}
	held := &proc.Tree{Lasting: true}
	if err := held.Start(cmd); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	if err := held.Held(); err != nil {
		log.Debug().Int("pid", pid).Err(err).Msg("Command has no separate job object; only known descendants will be terminated on exit")
		held.Close()
		return nil
	}
	keepTree(pid, held)
	return nil
}

// enter adopts an already-started process group root and its descendants into a job object.
func enter(cmd *exec.Cmd) {
	if cmd.Process == nil || !groupRoot(cmd) {
		return
	}
	pid := cmd.Process.Pid
	trees.Lock()
	defer trees.Unlock()
	if trees.held[pid] != nil {
		return
	}
	pruneTreesLocked()
	if _, err := adoptLocked(pid); err != nil && Running(pid) {
		log.Debug().Int("pid", pid).Err(err).Msg("Command has no separate job object; only known descendants will be terminated on exit")
	}
}

// keepTree records a tree under its root PID after pruning finished trees.
func keepTree(pid int, t *proc.Tree) {
	trees.Lock()
	defer trees.Unlock()
	pruneTreesLocked()
	holdLocked(pid, t)
}

// holdLocked records t under its root PID, making the held map on first use. Caller must hold trees.Lock().
func holdLocked(pid int, t *proc.Tree) {
	if trees.held == nil {
		trees.held = map[int]*proc.Tree{}
	}
	trees.held[pid] = t
}

// adoptLocked attaches pid and its descendants to a new job object. Caller must hold trees.Lock().
func adoptLocked(pid int) (*proc.Tree, error) {
	if pid <= 0 || pid == os.Getpid() {
		return nil, ErrGone
	}
	t := &proc.Tree{Lasting: true}
	if err := t.Adopt(pid, term.Descendants); err != nil {
		return nil, err
	}
	holdLocked(pid, t)
	return t, nil
}

// pruneTreesLocked closes and removes trees with no active processes. Caller must hold trees.Lock().
func pruneTreesLocked() {
	for pid, t := range trees.held {
		if n, err := t.Active(); err == nil && n == 0 {
			t.Close()
			delete(trees.held, pid)
		}
	}
}

// treeActive returns the active process count for pid's tree and whether the tree is tracked.
func treeActive(pid int) (uint32, bool) {
	trees.Lock()
	defer trees.Unlock()
	t := trees.held[pid]
	if t == nil {
		return 0, false
	}
	n, err := t.Active()
	if err != nil {
		return 1, true
	}
	return n, true
}

// treeMembers returns the PIDs of active processes in pid's tree and whether the tree is tracked.
func treeMembers(pid int) ([]int, bool) {
	trees.Lock()
	defer trees.Unlock()
	t := trees.held[pid]
	if t == nil {
		return nil, false
	}
	pids, err := t.Members()
	return pids, err == nil
}

// endTree terminates all processes in pid's tree if born matches (or is 0), returning ErrGone if missing.
func endTree(pid int, born int64) error {
	trees.Lock()
	defer trees.Unlock()
	t := trees.held[pid]
	if t == nil || born != 0 && t.Born() != born {
		return ErrGone
	}
	return t.Kill()
}
