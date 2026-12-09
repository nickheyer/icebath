package app

import (
	"bufio"
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	terminalconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// typeShell is the ID for the choice that lets the user type a shell missing from the list
const typeShell = "\x00"

// unusable lists the /etc/shells names that are not interactive shells: shells that only refuse a sign-in, restricted shells, and
// shells that serve a single program
var unusable = []string{"nologin", "false", "true", "rbash", "rzsh", "rksh", "rssh", "scponly"}

// shells returns the interactive shells that /etc/shells lists and that exist on this computer. It lists each shell once and sorts the
// list by shell name.
func shells() []string {
	f, err := os.Open("/etc/shells")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	seen := map[string]bool{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		name := filepath.Base(line)
		if line == "" || strings.HasPrefix(line, "#") || !fsx.IsFile(line) || slices.Contains(unusable, name) ||
			strings.HasSuffix(name, "-shell") {
			continue
		}
		// A shell listed in two folders that resolve to the same folder, such as /bin and /usr/bin, appears once. The check resolves
		// only the folder, so sh stays a separate entry even when it links to another shell, because the user knows it by the name sh
		if at := filepath.Join(fsx.Resolved(filepath.Dir(line)), name); !seen[at] {
			seen[at] = true
			out = append(out, line)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return strings.Compare(filepath.Base(a), filepath.Base(b)) })
	return out
}

// pickShell opens a picker for the shell that a terminal window runs: a shell that this computer lists, or a typed command. The empty
// key clears the setting, so the window runs the login shell. pickShell reads the shells off the UI loop while the hub shows a busy
// message, and opens the list after the read only when the hub is still on screen.
func pickShell(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	key := cmp.Or(ask.Key, terminalconfig.Shell)
	var current string
	yaml.Unmarshal([]byte(ask.Values[key]), &current)
	keep := func(value string) tea.Cmd { return ask.Done(map[string]string{key: strconv.Quote(value)}) }
	hub.Busy("Reading this computer's shells...")
	return tui.Async(func() func() tea.Cmd {
		found := shells()
		return func() tea.Cmd {
			hub.Quiet()
			if !hub.Shown() {
				return nil
			}
			var choices []tui.Choice
			for _, path := range found {
				// A shell is listed by the file this computer names it in, so its path is made safe to draw
				choices = append(choices, tui.Choice{ID: path, Title: plain(filepath.Base(path)), Detail: plain(path)})
			}
			choices = append(choices, tui.Choice{ID: typeShell, Title: "Type the command", Detail: "A shell this list lacks, or one with options"})
			return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Shell"), ask.Intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
				if choice.ID != typeShell {
					return keep(choice.ID)
				}
				field := cards.Field{Label: "Shell", Value: current, Path: cards.PathProgram,
					Help: "The command that starts the shell, with its arguments."}
				return kit.Ask(hub, "Shell", field, "Save", func(text string) tea.Cmd { return keep(strings.TrimSpace(text)) })
			})
		}
	})
}
