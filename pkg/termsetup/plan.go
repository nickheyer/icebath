// Package termsetup computes configuration plans and undo plans for terminal emulators without writing to disk.
package termsetup

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

// System abstracts OS, environment, filesystem, clock, and command execution for planning.
type System struct {
	// GOOS is the Go operating system name (darwin, linux, windows).
	GOOS string
	// Env returns an environment variable value, or an empty string if unset.
	Env  func(name string) string
	Home string
	Now  time.Time
	// Read returns file contents, or fs.ErrNotExist if absent.
	Read func(path string) ([]byte, error)
	// Ask runs a command and returns its output for non-file settings such as macOS defaults.
	Ask func(argv ...string) (string, error)
}

// Terminal identifies a supported terminal emulator and its detection rule.
type Terminal struct {
	ID, Name, Known string
}

// Change describes a single file write, deletion (when After and Run are nil), or command execution.
type Change struct {
	Path          string
	Before, After []byte
	Backup        string
	Run           []string
	// Edits is the config file path modified indirectly by Run.
	Edits string
	// Gives describes the capabilities enabled by this change.
	Gives []string
	// Cleanup runs this change even when an earlier change fails.
	Cleanup bool
}

// Plan stores the computed changes, missing keys, user notes, and refusal reason for a terminal.
type Plan struct {
	Terminal Terminal
	Changes  []Change
	// Missing lists keys or features the terminal lacks before applying Changes.
	Missing []string
	// Notes lists informational messages for the user.
	Notes []string
	// Refused explains why no changes can be applied, or is empty if planning succeeded.
	Refused string
}

// Done reports whether the terminal needs no changes.
func (p Plan) Done() bool {
	return p.Refused == "" && len(p.Changes) == 0 && len(p.Missing) == 0
}

// Files returns the target config file paths modified by the plan, in order.
func (p Plan) Files() []string {
	var out []string
	for _, change := range p.Changes {
		switch {
		case change.Edits != "":
			out = append(out, change.Edits)
		case len(change.Run) == 0 && change.After != nil:
			out = append(out, change.Path)
		}
	}
	return out
}

// Marker comments delimiting /terminal-setup blocks in config files.
const (
	beginMark = "icebath: added by /terminal-setup for the terminal app's keys"
	endMark   = "icebath: end of /terminal-setup block"
)

// Kitty keyboard protocol sequences for shift+enter and ctrl+enter.
const (
	shiftEnter = "\x1b[13;2u"
	ctrlEnter  = "\x1b[13;5u"
)

// read returns file contents, or (nil, nil) if the file does not exist.
func read(sys System, path string) ([]byte, error) {
	data, err := sys.Read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// backupOf returns a timestamped backup path for path.
func backupOf(path string, now time.Time) string {
	return path + ".backup." + strings.NewReplacer(":", "-", ".", "-").Replace(now.UTC().Format("2006-01-02T15:04:05.000Z"))
}

// rewrite creates a Change that replaces path with after, backing up before if it exists.
func rewrite(path string, before, after []byte, now time.Time, gives []string) Change {
	change := Change{Path: path, Before: before, After: after, Gives: gives}
	if before != nil {
		change.Backup = backupOf(path, now)
	}
	return change
}

// marked wraps lines in beginMark and endMark comment lines.
func marked(comment string, lines ...string) []string {
	return append(append([]string{comment + " " + beginMark}, lines...), comment+" "+endMark)
}

// unmarked removes the marked /terminal-setup block and returns whether one was found.
func unmarked(text string) (string, bool) {
	begin := strings.Index(text, beginMark)
	end := strings.LastIndex(text, endMark)
	if begin < 0 || end < begin {
		return text, false
	}
	start := strings.LastIndex(text[:begin], "\n") + 1
	stop := len(text)
	if nl := strings.Index(text[end:], "\n"); nl >= 0 {
		stop = end + nl + 1
	}
	return text[:start] + text[stop:], true
}

// holds reports whether text contains a /terminal-setup marker.
func holds(text []byte) bool {
	return strings.Contains(string(text), beginMark)
}

// underHome joins parts under sys.Home.
func underHome(sys System, parts ...string) string {
	return filepath.Join(append([]string{sys.Home}, parts...)...)
}

// configHome returns XDG_CONFIG_HOME if absolute, otherwise ~/.config.
func configHome(sys System) string {
	if dir := sys.Env("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return dir
	}
	return underHome(sys, ".config")
}
