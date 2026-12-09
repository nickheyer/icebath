package app

import (
	"cmp"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termsetup"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// setupContext is the key context for the plan page that /terminal-setup shows, and setupWrite is the action that applies the changes
const (
	setupContext = "terminalsetup"
	setupWrite   = "terminalsetup.write"
)

var setupKeys = []keys.Action{
	{ID: setupWrite, Context: setupContext, Label: "apply", Doc: "Apply the terminal setup plan",
		Default: []string{"enter"}},
}

// terminalSetupScreen is the /terminal-setup screen. It shows the changes that the terminal running the app needs to send every key to the
// app, as a plan before anything is written, and applies them only when the user confirms. Undo removes the changes that the setup added
func terminalSetupScreen() tui.Screen {
	return tui.Screen{
		ID:      "terminal-setup",
		Group:   tui.GroupApp,
		Order:   65,
		Title:   "Terminal setup",
		Short:   "Configure terminal keyboard support",
		Slash:   []string{"terminal-setup"},
		Usage:   "[" + strings.Join(terminalIDs(), "|") + "|undo [terminal]]",
		Actions: setupKeys,
		Where:   map[string]string{setupContext: "terminal setup"},
		Open:    openSetup,
	}
}

// terminalIDs returns the IDs for the terminals that the setup knows, in the form that /terminal-setup accepts
func terminalIDs() []string {
	var ids []string
	for _, t := range termsetup.Terminals {
		ids = append(ids, t.ID)
	}
	return ids
}

// openSetup works out, off the UI loop, the changes that the setup or its undo would make for the named terminal, or for each terminal that
// termsetup.Detect finds when the argument has no terminal name, and shows them as a plan
func openSetup(kit *tui.Kit, argument string) tea.Cmd {
	words := strings.Fields(strings.ToLower(argument))
	undo := len(words) > 0 && words[0] == "undo"
	if undo {
		words = words[1:]
	}
	var named []termsetup.Terminal
	switch {
	case len(words) == 0 || len(words) == 1 && words[0] == "auto":
	case len(words) == 1:
		t, ok := termsetup.Find(words[0])
		if !ok {
			return kit.WM.Toast("There is no terminal "+words[0]+". The terminals are "+strs.And(terminalIDs())+".", wm.Warn, wm.DefaultToastTTL)
		}
		named = []termsetup.Terminal{t}
	default:
		return kit.WM.Toast("Give at most one terminal to set up or undo.", wm.Warn, wm.DefaultToastTTL)
	}
	return tui.Async(func() func() tea.Cmd {
		sys := termsetup.Here(kit.Env.Ctx)
		terminals := named
		if len(terminals) == 0 {
			terminals = termsetup.Detect(sys)
		}
		var plans []termsetup.Plan
		for _, t := range terminals {
			if undo {
				plans = append(plans, termsetup.Undo(t, sys))
			} else {
				plans = append(plans, termsetup.Setup(t, sys))
			}
		}
		if len(plans) == 0 {
			plans = []termsetup.Plan{termsetup.Unknown()}
		}
		return func() tea.Cmd { return showSetup(kit, plans, undo) }
	})
}

// changing reports whether any plan has something to change
func changing(plans []termsetup.Plan) bool {
	for _, plan := range plans {
		if plan.Refused == "" && len(plan.Changes) > 0 {
			return true
		}
	}
	return false
}

// showSetup shows the plans on a page: for each terminal, the keys it misses, each file to write with the lines that go into it and the
// backup path, and each program to run. The apply key makes the changes while there are changes to make, and a toast then reports the
// result and the plan notes
func showSetup(kit *tui.Kit, plans []termsetup.Plan, undo bool) tea.Cmd {
	var hub *cards.Hub
	var page *cards.Page
	busy := false
	page = cards.NewPage(kit.Env, cards.PageSpec{
		Title:   "Terminal setup",
		Key:     "terminal-setup",
		Lines:   func(int) []string { return setupLines(kit, plans, undo) },
		Context: setupContext,
		Actions: map[string]func(*cards.Page) tea.Cmd{setupWrite: func(*cards.Page) tea.Cmd {
			if busy || !changing(plans) {
				return nil
			}
			busy = true
			note := hub.Busy("Applying the setup...")
			made := plans
			return tui.Async(func() func() tea.Cmd {
				var done, notes, failed []string
				for _, plan := range made {
					if plan.Refused != "" || len(plan.Changes) == 0 {
						continue
					}
					if err := termsetup.Apply(kit.Env.Ctx, plan); err != nil {
						failed = append(failed, plan.Terminal.Name+": "+err.Error())
						continue
					}
					done = append(done, plan.Terminal.Name)
					notes = append(notes, plan.Notes...)
				}
				// When a change fails, the page stays open and reads its plans again, so the page shows the completed changes as done and a
				// second try makes only the remaining changes
				var fresh []termsetup.Plan
				if len(failed) > 0 {
					sys := termsetup.Here(kit.Env.Ctx)
					for _, plan := range made {
						switch {
						case plan.Terminal.ID == "":
							fresh = append(fresh, plan)
						case undo:
							fresh = append(fresh, termsetup.Undo(plan.Terminal, sys))
						default:
							fresh = append(fresh, termsetup.Setup(plan.Terminal, sys))
						}
					}
				}
				return func() tea.Cmd {
					busy = false
					hub.Over(note)
					var said []string
					switch {
					case len(done) == 0:
					case undo:
						said = append(said, "Removed the /terminal-setup changes from "+strs.And(done)+".")
					default:
						said = append(said, strs.And(done)+" is set up.")
					}
					said = append(said, notes...)
					if len(failed) > 0 {
						plans = fresh
						return kit.WM.Toast(strings.Join(append(said, failed...), " "), wm.Error, wm.DefaultToastTTL)
					}
					return tea.Batch(hub.Close(page), kit.WM.Toast(strings.Join(said, " "), wm.Success, wm.DefaultToastTTL))
				}
			})
		}},
		Hints: func(*cards.Page) []wm.Hint {
			if !changing(plans) {
				return nil
			}
			return []wm.Hint{{Action: setupWrite, Label: "apply"}}
		},
	})
	var cmd tea.Cmd
	hub, cmd = kit.Show("terminal-setup", page)
	return cmd
}

// setupLines returns the plan page's lines: a section for each terminal that says what the terminal misses, each program the setup runs and
// each file it writes with the lines it adds, or the plan's notes when it changes nothing.
func setupLines(kit *tui.Kit, plans []termsetup.Plan, undo bool) []string {
	t := kit.Env.Theme
	var sections [][]string
	for _, plan := range plans {
		lines := []string{render.Group(cmp.Or(plan.Terminal.Name, "This terminal"), t)}
		if plan.Terminal.Known != "" {
			lines = append(lines, render.Dim("Known here as "+plan.Terminal.Known+".", t))
		}
		if len(plan.Missing) > 0 && !undo {
			lines = append(lines, "It does not send "+strs.And(plan.Missing)+".")
		}
		if plan.Refused != "" {
			sections = append(sections, append(lines, plan.Refused))
			continue
		}
		for _, change := range plan.Changes {
			switch {
			case len(change.Run) > 0 && change.Edits != "":
				lines = append(lines, "Runs "+strings.Join(change.Run, " ")+", which changes "+change.Edits+".")
			case len(change.Run) > 0:
				lines = append(lines, "Runs "+strings.Join(change.Run, " "))
			case change.After == nil:
			case change.Before == nil:
				lines = append(lines, "Creates "+change.Path+":")
				lines = append(lines, added(change, t)...)
			case undo:
				lines = append(lines, "Removes the /terminal-setup changes from "+change.Path+" and saves a backup as "+change.Backup+".")
			default:
				lines = append(lines, "Adds to "+change.Path+" and saves a backup as "+change.Backup+":")
				lines = append(lines, added(change, t)...)
			}
		}
		if len(plan.Changes) == 0 {
			lines = append(lines, plan.Notes...)
		}
		sections = append(sections, lines)
	}
	return render.Blocks(sections...)
}

// added returns the lines that a change adds to its file, dim like other quoted file content, leaving out the lines the file has already.
func added(change termsetup.Change, t theme.Theme) []string {
	before := map[string]int{}
	for _, line := range strings.Split(string(change.Before), "\n") {
		before[line]++
	}
	var out []string
	for _, line := range strings.Split(strings.TrimRight(string(change.After), "\n"), "\n") {
		if before[line] > 0 {
			before[line]--
			continue
		}
		out = append(out, render.Dim(line, t))
	}
	return out
}
