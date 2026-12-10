package app

import (
	"path/filepath"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
)

// stashUsage is the /stash argument syntax shown in help and usage messages.
const stashUsage = "[list|pop [n]|drop [n]|clear]"

// stashFolder returns the directory under the icebath home directory for stashed drafts, or "" if no home directory is available.
func stashFolder() string {
	root, _, err := profile.Home()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "stash")
}

// stashIn persists the prompt stash to disk only when this terminal owns the active session.
func (c *chat) stashIn() tea.Cmd {
	if c.id == "" || c.log.state == nil || !c.log.state.GetMine() {
		return c.composer.StashIn("", "")
	}
	return c.composer.StashIn(c.desk.stashes, c.id)
}

// stash handles /stash subcommands (list, pop, drop, clear) or restores/lists stashed drafts when run without arguments.
func (c *chat) stash(argument string) (tea.Cmd, bool) {
	words := strings.Fields(argument)
	// place parses an optional 1-based stash index into a 0-based index (defaulting to 0, the newest item).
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
		c.say(strings.TrimSpace("/stash "+argument), "Usage: /stash "+stashUsage+". With no arguments, restores your stashed message "+
			"or lists stashed messages when multiple exist.")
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
