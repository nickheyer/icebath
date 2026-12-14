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

// Key context and apply action ID for the /terminal-setup plan view.
const (
	setupContext = "terminalsetup"
	setupWrite   = "terminalsetup.write"
)

var setupKeys = []keys.Action{
	{ID: setupWrite, Context: setupContext, Label: "apply", Doc: "Apply the terminal setup plan",
		Default: []string{"enter"}},
}

// terminalSetupScreen builds the /terminal-setup screen, previewing terminal config changes (or undo steps) before applying them.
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

// terminalIDs returns supported terminal IDs accepted by /terminal-setup.
func terminalIDs() []string {
	var ids []string
	for _, t := range termsetup.Terminals {
		ids = append(ids, t.ID)
	}
	return ids
}

// openSetup computes setup or undo plans off the UI loop for the target or auto-detected terminals.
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
			return kit.WM.Toast("Unknown terminal "+words[0]+". Supported terminals: "+strs.And(terminalIDs())+".", wm.Warn, wm.DefaultToastTTL)
		}
		named = []termsetup.Terminal{t}
	default:
		return kit.WM.Toast("Specify at most one terminal to configure or undo.", wm.Warn, wm.DefaultToastTTL)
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

// changing reports whether any plan has pending, unblocked changes.
func changing(plans []termsetup.Plan) bool {
	for _, plan := range plans {
		if plan.Refused == "" && len(plan.Changes) > 0 {
			return true
		}
	}
	return false
}

// showSetup renders the terminal setup plan page and handles applying changes.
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
			note := hub.Busy("Applying terminal setup...")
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
				// Recompute plans on partial failure so completed steps do not re-run on retry.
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
						said = append(said, "Removed /terminal-setup changes from "+strs.And(done)+".")
					default:
						said = append(said, "Configured "+strs.And(done)+".")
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

// setupLines formats each terminal's missing capabilities, planned commands or file edits, and notes.
func setupLines(kit *tui.Kit, plans []termsetup.Plan, undo bool) []string {
	t := kit.Env.Theme
	var sections [][]string
	for _, plan := range plans {
		lines := []string{render.Group(cmp.Or(render.CleanLine(plan.Terminal.Name), "This terminal"), t)}
		if known := render.CleanLine(plan.Terminal.Known); known != "" {
			lines = append(lines, render.Dim("Known here as "+known+".", t))
		}
		if len(plan.Missing) > 0 && !undo {
			lines = append(lines, "Terminal does not send "+strs.And(plan.Missing)+".")
		}
		if refused := render.Clean(plan.Refused); refused != "" {
			sections = append(sections, append(lines, refused))
			continue
		}
		for _, change := range plan.Changes {
			path, backup, edits := render.CleanLine(change.Path), render.CleanLine(change.Backup), render.CleanLine(change.Edits)
			run := render.CleanLine(strings.Join(change.Run, " "))
			switch {
			case len(change.Run) > 0 && edits != "":
				lines = append(lines, "Runs "+run+", which changes "+edits+".")
			case len(change.Run) > 0:
				lines = append(lines, "Runs "+run)
			case change.After == nil:
			case change.Before == nil:
				lines = append(lines, "Creates "+path+":")
				lines = append(lines, added(change, t)...)
			case undo:
				lines = append(lines, "Removes /terminal-setup changes from "+path+" (backup: "+backup+").")
			default:
				lines = append(lines, "Updates "+path+" (backup: "+backup+"):")
				lines = append(lines, added(change, t)...)
			}
		}
		if len(plan.Changes) == 0 {
			for _, note := range plan.Notes {
				lines = append(lines, render.Clean(note))
			}
		}
		sections = append(sections, lines)
	}
	return render.Blocks(sections...)
}

// added returns dimmed lines newly added by change, excluding lines already in the file.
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
		out = append(out, render.Dim(render.Clean(line), t))
	}
	return out
}
