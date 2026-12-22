// Package fence prevents processes started by this process from modifying a set of protected paths
// using operating-system isolation. Writes, creations, removals, and renames fail immediately in
// the child process regardless of how far it has detached, while this process can still write them.
package fence

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
)

// Mode identifies the operating-system mechanism protecting the kept paths.
type Mode string

const (
	// No mechanism protects the kept paths on this host.
	None Mode = ""
	// Started processes run in a mount namespace where every kept path is a read-only bind mount.
	Namespace Mode = "namespace"
	// Started processes run under a Landlock ruleset allowing writes everywhere except the kept paths and their ancestors.
	Landlock Mode = "landlock"
	// Started processes run under a macOS Seatbelt sandbox profile denying writes to the kept paths.
	Sandbox Mode = "sandbox"
	// This process holds read-only-share handles on kept files and folders and denies new entries on kept folders.
	Handles Mode = "handles"
	// Every kept file and folder carries the BSD user-immutable file flag.
	Flags Mode = "flags"
)

// UserImmutable is the BSD user-immutable file flag (UF_IMMUTABLE) set by the Flags mechanism.
// While set, writes, removals, and renames fail until the owner clears the flag.
const UserImmutable = 0x2

// State describes the protection mechanism active on this host.
type State struct {
	Mode Mode
	// Number of protected paths.
	Paths int
	// Landlock ABI version reported by the kernel when Mode is Landlock.
	Version int
	// Reason no mechanism is active, or why a stronger mechanism was not used. Empty otherwise.
	Why string
	// Last error encountered while applying the mechanism. Empty when everything succeeded.
	Fault string
}

// kept tracks the union of protected paths across all owners.
var kept struct {
	sync.Mutex
	owners map[string][]string
	paths  []string
	stamp  uint64
	// Closed when stamp advances, or nil when no caller is waiting.
	moved chan struct{}
	// True while this process enforces protection, from arm or from the first enforcing call after Arming. Until then, paths are
	// recorded without applying OS protection.
	armed bool
	// True once Start ran a command outside every mechanism, finding nothing kept or protection not enforced, so a mechanism that
	// confines commands only as they start has to start it again once paths are kept
	loose bool
}

// life holds what Arming handed over and the background work the protection runs. Lock order: life.Mutex -> kept.Mutex.
var life struct {
	// Held while an enforcing call gathers the kept paths and enforces them, so each happens once
	sync.Mutex
	// Context the protection lasts for and the call that keeps every owner's paths, nil before Arming and once the protection ended
	ctx  context.Context
	keep func()
	// True once keep ran for the current hand-over
	gathered bool
	// Unregisters the end of the protection from ctx, nil until the first enforcing call enforces it
	stop func() bool
	// True once the protection ended, so no background work starts again until it is enforced again
	over atomic.Bool
	// Goroutines the protection runs: Landlock lanes, the Windows wake listener and the holds it defers, and the end of the protection
	work sync.WaitGroup
}

// bumpLocked advances the stamp and wakes any waiters on Moved, so their commands start again under the current paths. Caller must
// hold kept.Mutex.
func bumpLocked() {
	kept.stamp++
	kept.loose = false
	if kept.moved != nil {
		close(kept.moved)
		kept.moved = nil
	}
}

// arm enforces OS-level protection for all kept paths in this process at once. A process that runs agent commands hands its protection
// over with Arming instead, which enforces it at the first moment one of them could start. Processes that run no agent commands leave
// it unarmed so they acquire no handles, flags or namespaces.
func arm() {
	kept.Lock()
	defer kept.Unlock()
	if kept.armed {
		return
	}
	kept.armed = true
	life.over.Store(false)
	if len(kept.paths) > 0 && !apply(kept.paths, kept.loose) {
		bumpLocked()
	}
}

// Arming hands over what this process needs to enforce protection the first time it has to: keep, which keeps every owner's paths
// through Keep, and ctx, which the protection lasts for. Nothing is read, held, or started until the first Start, Hold, Elevates, Kept,
// or Renew, which gathers the paths keep keeps and enforces them before it returns. Two calls gather the paths without enforcing them:
// the first Read, so the state it returns counts them, and the first Writing where the mechanism holds kept paths against this process
// too, so the write can lift them. When ctx ends, this process stops enforcing protection and the background work it ran stops. Close
// waits for that work.
func Arming(ctx context.Context, keep func()) {
	life.Lock()
	defer life.Unlock()
	life.ctx, life.keep, life.gathered = ctx, keep, false
}

// gatherLocked runs the handed-over keep once. Caller must hold life.Mutex.
func gatherLocked() {
	if life.keep == nil || life.gathered {
		return
	}
	life.keep()
	life.gathered = true
}

// gather runs the handed-over keep once, without enforcing what it keeps.
func gather() {
	life.Lock()
	defer life.Unlock()
	gatherLocked()
}

// enforce gathers the handed-over paths and enforces protection on them, the first time this process reaches a call that a command or a
// write could follow. Without a hand-over, protection is only what arm turned on.
func enforce() {
	life.Lock()
	defer life.Unlock()
	if life.keep == nil {
		return
	}
	gatherLocked()
	kept.Lock()
	defer kept.Unlock()
	if kept.armed {
		return
	}
	kept.armed = true
	life.over.Store(false)
	// No command started under protection yet, so only commands that started outside every mechanism have to start again.
	if len(kept.paths) > 0 && !apply(kept.paths, kept.loose) && kept.loose {
		bumpLocked()
	}
	life.work.Add(1)
	life.stop = context.AfterFunc(life.ctx, func() {
		defer life.work.Done()
		end()
	})
}

// end ends the protection Arming handed over: this process stops enforcing it, and the background work it ran stops.
func end() {
	life.Lock()
	life.ctx, life.keep, life.gathered, life.stop = nil, nil, false, nil
	life.over.Store(true)
	kept.Lock()
	kept.armed = false
	kept.Unlock()
	life.Unlock()
	halt()
}

// Close ends the protection Arming handed over, if its context did not end it already, and waits for the background work it ran.
func Close() {
	life.Lock()
	stop, handed := life.stop, life.keep != nil
	life.Unlock()
	switch {
	case stop != nil && stop():
		end()
		life.work.Done()
	case stop == nil && handed:
		end()
	}
	life.work.Wait()
}

// Hold enforces protection before this process starts a command some other way than Start, or before a tool this process runs writes
// files, so every kept path is held by the time the command or the write could reach it.
func Hold() {
	enforce()
}

// armed reports whether this process enforces protection.
func armed() bool {
	kept.Lock()
	defer kept.Unlock()
	return kept.armed
}

// Keep replaces the set of protected paths owned by owner. Each path must be absolute with
// symlinks resolved. Relative and duplicate entries are ignored. The OS protects the union of
// all owners' paths.
func Keep(owner string, paths []string) {
	clean := make([]string, 0, len(paths))
	for _, p := range paths {
		if p = filepath.Clean(p); filepath.IsAbs(p) && !slices.Contains(clean, p) {
			clean = append(clean, p)
		}
	}
	slices.Sort(clean)
	kept.Lock()
	defer kept.Unlock()
	if slices.Equal(kept.owners[owner], clean) {
		return
	}
	if kept.owners == nil {
		kept.owners = map[string][]string{}
	}
	if len(clean) == 0 {
		delete(kept.owners, owner)
	} else {
		kept.owners[owner] = clean
	}
	var union []string
	for _, held := range kept.owners {
		union = append(union, held...)
	}
	slices.Sort(union)
	union = slices.Compact(union)
	if slices.Equal(union, kept.paths) {
		return
	}
	kept.paths = union
	if kept.armed && !apply(union, kept.loose) {
		bumpLocked()
	}
}

// Kept returns the paths currently enforced by the OS, or nil when unarmed. After Arming it enforces protection first.
func Kept() []string {
	enforce()
	if !armed() {
		return nil
	}
	return held()
}

// held returns a copy of the tracked path union.
func held() []string {
	kept.Lock()
	defer kept.Unlock()
	return slices.Clone(kept.paths)
}

// Stamp returns a generation counter that increments whenever already-running processes no longer
// match the current kept set (non-live mechanisms such as Landlock or Sandbox, and commands started
// outside a namespace while nothing is kept). Live mechanisms update running processes directly
// and leave Stamp unchanged.
func Stamp() uint64 {
	kept.Lock()
	defer kept.Unlock()
	return kept.stamp
}

// Moved returns a channel that closes as soon as Stamp differs from stamp. If Stamp has already
// advanced, the returned channel is already closed.
func Moved(stamp uint64) <-chan struct{} {
	kept.Lock()
	defer kept.Unlock()
	if kept.stamp != stamp {
		gone := make(chan struct{})
		close(gone)
		return gone
	}
	if kept.moved == nil {
		kept.moved = make(chan struct{})
	}
	return kept.moved
}

// Start starts cmd under the active protection mechanism so neither it nor any descendant can
// write the kept paths. After Arming it enforces protection first. When unarmed, nothing is kept,
// or no mechanism is active, it calls cmd.Start.
func Start(cmd *exec.Cmd) error {
	enforce()
	paths := held()
	if len(paths) == 0 || !armed() {
		if err := cmd.Start(); err != nil {
			return err
		}
		kept.Lock()
		kept.loose = true
		kept.Unlock()
		return nil
	}
	return start(cmd, paths)
}

// Run starts cmd through Start and waits for it to exit.
func Run(cmd *exec.Cmd) error {
	if err := Start(cmd); err != nil {
		return err
	}
	return cmd.Wait()
}

// Output runs cmd through Run and returns its standard output. If cmd.Stderr was nil and the
// command exits with an error, ExitError.Stderr is populated with the captured standard error.
func Output(cmd *exec.Cmd) ([]byte, error) {
	if cmd.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	var out, said bytes.Buffer
	cmd.Stdout = &out
	captured := cmd.Stderr == nil
	if captured {
		cmd.Stderr = &said
	}
	err := Run(cmd)
	var exit *exec.ExitError
	if captured && errors.As(err, &exit) {
		exit.Stderr = said.Bytes()
	}
	return out.Bytes(), err
}

// CombinedOutput runs cmd through Run and returns its combined standard output and standard error.
func CombinedOutput(cmd *exec.Cmd) ([]byte, error) {
	if cmd.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	if cmd.Stderr != nil {
		return nil, errors.New("exec: Stderr already set")
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := Run(cmd)
	return out.Bytes(), err
}

// Writing temporarily relaxes OS protection on paths at, inside, or above the given paths (or all
// protected paths if none are specified) so this process can perform its own write. The returned
// cleanup function restores protection after writing. This also coordinates with armed
// processes on Windows and lifts user-immutable flags on BSD even when this process is unarmed,
// so there it gathers the paths Arming handed over first.
func Writing(paths ...string) func() {
	var clean []string
	for _, p := range paths {
		if p != "" {
			clean = append(clean, filepath.Clean(p))
		}
	}
	if holdsAll {
		gather()
	}
	return lift(held(), clean)
}

// Renew reapplies the OS hold on kept paths after an external change, such as a replaced inode,
// a cleared file flag, or a new entry inside a kept folder. After Arming it enforces protection first.
func Renew() {
	enforce()
	if paths := held(); len(paths) > 0 && armed() {
		renew(paths)
	}
}

// Read probes the host mechanism if needed and returns the current protection state. After Arming it gathers the handed-over paths
// first, so Paths counts them before the first enforcing call, and enforces nothing.
func Read() State {
	gather()
	paths := held()
	s := state()
	s.Paths = len(paths)
	return s
}

// Elevates reports whether a newly started command can still gain another user's privileges
// (for example via sudo). On Linux, unprivileged isolation mechanisms drop privilege elevation.
// After Arming it enforces protection first, since a command started next runs under it.
func Elevates() bool {
	enforce()
	return len(held()) == 0 || !armed() || elevates()
}

// reaches reports whether path matches, is inside, or contains any entry in among (or whether among is empty).
func reaches(path string, among []string) bool {
	if len(among) == 0 {
		return true
	}
	for _, other := range among {
		if within(path, other) || within(other, path) {
			return true
		}
	}
	return false
}

// within reports whether path is dir or inside dir.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !filepath.IsAbs(rel) && (len(rel) < 3 || rel[:3] != ".."+string(filepath.Separator))
}
