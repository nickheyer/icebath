// What the terminals icebath knows need for the terminal app to get every key it acts on, and the changes that give it to them: computed
// as plans from what is read, nothing written here
package termsetup

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

// What the setup reads of the computer it runs on
type System struct {
	// Operating system as Go names it: darwin, linux, windows
	GOOS string
	// A variable of the environment, empty when unset
	Env  func(name string) string
	Home string
	Now  time.Time
	// What a file holds, an error that is fs.ErrNotExist for one that is not there
	Read func(path string) ([]byte, error)
	// Ask returns a program's output when run with the arguments, for settings that are not stored in a text file, such as macOS program
	// settings
	Ask func(argv ...string) (string, error)
}

// A terminal the setup knows: its id, as /terminal-setup takes it, its name, and how the setup tells it is the one the app runs in
type Terminal struct {
	ID, Name, Known string
}

// One change of a plan: a file written whole, with what it holds before, nil for one not there, and after, copied first to its backup when
// it was there. A program run with its arguments; or, with neither After nor Run, a file of the setup's own taken away
type Change struct {
	Path          string
	Before, After []byte
	Backup        string
	Run           []string
	// Edits names another program's file that Run changes.
	Edits string
	// What the change gives the terminal, in words, such as "shift+enter breaks a line"
	Gives []string
}

// What the setup of a terminal does: its changes, the keys and abilities it misses as it stands, what is said to the user, and why
// nothing can be done where nothing can
type Plan struct {
	Terminal Terminal
	Changes  []Change
	// Keys and abilities the terminal does not give the app as it stands, which the changes give it. None for a terminal set up already or
	// that needs nothing
	Missing []string
	// Sentences said to the user: what was found, what to do once the changes are made
	Notes []string
	// Why nothing is done, a sentence. Empty for a plan that can be carried out
	Refused string
}

// Whether the terminal gives the app every key it acts on already: nothing to change and nothing missing
func (p Plan) Done() bool {
	return p.Refused == "" && len(p.Changes) == 0 && len(p.Missing) == 0
}

// Files returns the other programs' files the plan writes, in the plan's order.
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

// First and last line of what the setup adds to a file of text, after the mark of a comment of that file, so undo takes out exactly that
const (
	beginMark = "icebath: added by /terminal-setup for the terminal app's keys"
	endMark   = "icebath: end of what /terminal-setup added"
)

// The key sequences the setup has terminals send, as the app reads them: the keyboard protocol's encoding of a key with its modifiers
const (
	shiftEnter = "\x1b[13;2u"
	ctrlEnter  = "\x1b[13;5u"
)

// What a file holds, nil with no error for a file that is not there
func read(sys System, path string) ([]byte, error) {
	data, err := sys.Read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// Where a file is copied before the setup changes it, alpha's name: the file's own with .backup. and the time
func backupOf(path string, now time.Time) string {
	return path + ".backup." + strings.NewReplacer(":", "-", ".", "-").Replace(now.UTC().Format("2006-01-02T15:04:05.000Z"))
}

// The change of a file from what it holds to what it will, backed up first when it is there
func rewrite(path string, before, after []byte, now time.Time, gives []string) Change {
	change := Change{Path: path, Before: before, After: after, Gives: gives}
	if before != nil {
		change.Backup = backupOf(path, now)
	}
	return change
}

// The lines of a block the setup adds, between the marks as comments of the file
func marked(comment string, lines ...string) []string {
	return append(append([]string{comment + " " + beginMark}, lines...), comment+" "+endMark)
}

// The text without the block the setup added, false when it holds none: from the line of the first mark to that of the last, each whole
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

// Whether the text holds the block the setup added
func holds(text []byte) bool {
	return strings.Contains(string(text), beginMark)
}

// A path under the home folder of the user, whatever it starts with
func underHome(sys System, parts ...string) string {
	return filepath.Join(append([]string{sys.Home}, parts...)...)
}

// The folder of the settings of the user on Linux and the other systems that follow XDG: XDG_CONFIG_HOME when it names a whole path,
// else .config in the home folder
func configHome(sys System) string {
	if dir := sys.Env("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return dir
	}
	return underHome(sys, ".config")
}
