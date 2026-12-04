package app

import (
	"path/filepath"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Usage of /stash, which the window answers a mistake with
const stashUsage = "[list|pop [n]|drop [n]|clear]"

// Folder the messages each session's window put aside are kept in: icebath's own, as the ids of sessions are unique across its profiles and
// what is put aside is of this computer's windows. Empty when icebath has no folder here
func stashFolder() string {
	root, _, err := profile.Home()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "stash")
}

// Binds the prompt's stash to the session's file while this window may write the session, so only the terminal that runs a session keeps
// its file. In memory while the window has no session, or another terminal or the server runs it
func (c *chat) stashIn() tea.Cmd {
	if c.id == "" || c.log.state == nil || !c.log.state.GetMine() {
		return c.composer.StashIn("", "")
	}
	return c.composer.StashIn(c.desk.stashes, c.id)
}

// /stash: brings back the message put aside, or opens the list of several, as the stash key does on an empty prompt. List opens them,
// pop brings back the one n back, drop deletes it, clear deletes them all
func (c *chat) stash(argument string) (tea.Cmd, bool) {
	words := strings.Fields(argument)
	// Place of the message the words name, 0 the newest, with the count of words that may follow the verb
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
