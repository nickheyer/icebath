// Package term runs programs on pseudo-terminals and provides headless terminal helpers for shells, process trees,
// window sizes, ANSI stripping, and pane resume tokens.
package term

import "time"

// DefaultScrollback is the default scrollback capacity in rows.
const DefaultScrollback = 10000

// Close escalation: a closing child gets closeGrace to exit after the hangup, then termGrace after SIGTERM before it is killed, and
// helpers that outlive it get helperGrace before the group is killed.
const (
	closeGrace  = 2 * time.Second
	termGrace   = 500 * time.Millisecond
	helperGrace = 1500 * time.Millisecond
)

// Command describes a program to execute in a terminal session.
type Command struct {
	Path string
	Args []string
	Dir  string
	Env  []string
}

// Exit records the exit code, signal, or error from an ended process.
type Exit struct {
	Code   int
	Signal string
	Err    error
}
