package app

import (
	"path/filepath"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
)

// stashUsage is the /stash argument syntax for the command list and for the usage message after a wrong argument
const stashUsage = "[list|pop [n]|drop [n]|clear]"

// stashFolder returns the folder for the messages that each session window stashes. The folder sits under the icebath home folder and not
// under a profile, because session IDs are unique across profiles and the stashed messages belong to the windows on this computer. It
// returns an empty string when icebath has no home folder on this computer
func stashFolder() string {
	root, _, err := profile.Home()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "stash")
}

// stashIn binds the prompt stash to the session file while this window may write the session, so only the terminal that runs a session
// keeps its file. The stash stays in memory while the window has no session or while another terminal or the server runs the session
func (c *chat) stashIn() tea.Cmd {
	if c.id == "" || c.log.state == nil || !c.log.state.GetMine() {
		return c.composer.StashIn("", "")
	}
	return c.composer.StashIn(c.desk.stashes, c.id)
}

// stash runs /stash. With no arguments it restores the stashed message, or opens the stash list when there are several, like the stash
// key on an empty prompt. list opens the stash list, pop restores the stashed message at position n, drop deletes that message, and clear
// deletes every stashed message. Without n, pop and drop act on the newest message
func (c *chat) stash(argument string) (tea.Cmd, bool) {
	words := strings.Fields(argument)
	// place turns the optional number after the verb into a stash index, where 0 is the newest message, and reports whether the words fit
	// the verb
	place := func() (int, bool) {
		switch len(words) {
		case 1:
			return 0, true
		case 2:
			n, err := strconv.Atoi(words[1])
			return n - 1, err == nil && n > 0
		}
		return 0, false
	}
	usage := func() (tea.Cmd, bool) {
		c.say(strings.TrimSpace("/stash "+argument), "Usage: /stash "+stashUsage+". With no arguments, it restores your stashed message, "+
			"or lists them when there are several.")
		return nil, true
	}
	if len(words) == 0 {
		if len(c.composer.PutAside()) == 0 {
			return c.composer.BrowseStash(), true
		}
		return c.composer.Action("composer.stash"), true
	}
	switch strings.ToLower(words[0]) {
	case "list":
		if len(words) > 1 {
			return usage()
		}
		return c.composer.BrowseStash(), true
	case "pop":
		at, ok := place()
		if !ok {
			return usage()
		}
		return c.composer.Unstash(at), true
	case "drop":
		at, ok := place()
		if !ok {
			return usage()
		}
		return c.composer.DropStashed(at), true
	case "clear":
		if len(words) > 1 {
			return usage()
		}
		return c.composer.ClearStash(), true
	}
	return usage()
}
