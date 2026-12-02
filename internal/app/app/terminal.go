package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termsetup"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Context of the keys of the plan /terminal-setup shows, and its action that makes the changes
const (
	setupContext = "terminalsetup"
	setupWrite   = "terminalsetup.write"
)

var setupKeys = []keys.Action{
	{ID: setupWrite, Context: setupContext, Label: "make the changes", Doc: "Make the changes the plan of /terminal-setup shows",
		Default: []string{"enter"}},
}

// Screen of /terminal-setup: what the terminal the app runs in needs to send it every key, shown as a plan before anything is written, made
// on the person's word; undo takes out what it added. As the app starts, a terminal that misses keys is said once
func terminalSetupScreen() tui.Screen {
	return tui.Screen{
		ID:      "terminal-setup",
		Group:   tui.GroupApp,
		Order:   65,
		Title:   "Terminal setup",
		Short:   "Make your terminal send every key the app needs",
		Slash:   []string{"terminal-setup"},
		Usage:   "[" + strings.Join(terminalIDs(), "|") + "|undo [terminal]]",
		Actions: setupKeys,
		Where:   map[string]string{setupContext: "terminal setup"},
		Open:    openSetup,
		Start:   hintSetup,
	}
}

// Ids of the terminals the setup knows, as /terminal-setup takes them
func terminalIDs() []string {
	var ids []string
	for _, t := range termsetup.Terminals {
		ids = append(ids, t.ID)
	}
	return ids
}

// Reads what the setup, or its undo, of the terminal named or of the one the app runs in would change, off the UI loop, and shows it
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
			return kit.WM.Toast("There is no terminal called "+words[0]+" to set up. The terminals are "+strs.And(terminalIDs())+".", wm.Warn,
				wm.DefaultToastTTL)
		}
		named = []termsetup.Terminal{t}
	default:
		return kit.WM.Toast("Usage: /terminal-setup [terminal], or /terminal-setup undo [terminal].", wm.Warn, wm.DefaultToastTTL)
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

// Whether any of the plans has something to change
func changing(plans []termsetup.Plan) bool {
	for _, plan := range plans {
		if plan.Refused == "" && len(plan.Changes) > 0 {
			return true
		}
	}
	return false
}

// The page of the plans: for each terminal what it misses, each file to be written with what goes into it and where its copy is kept, each
// program to be run, what is said after; the key that makes the changes while there are some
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
				// Where something failed the page stays, its plans read again, so what was made shows as made and a second try makes only
				// what is left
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
					var said []string
					switch {
					case len(done) == 0:
					case undo:
						said = append(said, "What /terminal-setup added to "+strs.And(done)+" is taken out.")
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
			return []wm.Hint{{Action: setupWrite, Label: "make the changes"}}
		},
	})
	var cmd tea.Cmd
	hub, cmd = kit.Show("terminal-setup", page)
	return cmd
}

// Lines of the page of the plans
func setupLines(kit *tui.Kit, plans []termsetup.Plan, undo bool) []string {
	t := kit.Env.Theme
	bold := lipgloss.NewStyle().Bold(true).Foreground(t.Accent)
	var lines []string
	for i, plan := range plans {
		if i > 0 {
			lines = append(lines, "")
		}
		name := plan.Terminal.Name
		if name == "" {
			name = "This terminal"
		}
		lines = append(lines, bold.Render(name))
		if plan.Terminal.Known != "" {
			lines = append(lines, render.Dim("Known here as "+plan.Terminal.Known+".", t))
		}
		if len(plan.Missing) > 0 && !undo {
			lines = append(lines, "It does not give the app "+strs.And(plan.Missing)+".")
		}
		if plan.Refused != "" {
			lines = append(lines, plan.Refused)
			continue
		}
		for _, change := range plan.Changes {
			switch {
			case len(change.Run) > 0:
				lines = append(lines, "Runs "+strings.Join(change.Run, " "))
			case change.After == nil:
			case change.Before == nil:
				lines = append(lines, "Makes "+change.Path+":")
				lines = append(lines, added(change)...)
			case undo:
				lines = append(lines, "Takes what /terminal-setup added out of "+change.Path+", a copy kept as "+change.Backup+".")
			default:
				lines = append(lines, "Adds to "+change.Path+", a copy kept as "+change.Backup+":")
				lines = append(lines, added(change)...)
			}
		}
		if len(plan.Changes) == 0 {
			lines = append(lines, plan.Notes...)
		} else if key := kit.Env.Keys.Display(setupWrite); key != "" {
			lines = append(lines, render.Dim(key+" makes the changes; nothing is written before.", t))
		}
	}
	return lines
}

// The lines a change adds to its file, indented, each that is not in it before
func added(change termsetup.Change) []string {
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
		out = append(out, "    "+line)
	}
	return out
}

// Says once, as the app starts, of a terminal the app runs in that misses keys it acts on and that /terminal-setup can set up
func hintSetup(kit *tui.Kit) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		sys := termsetup.Here(kit.Env.Ctx)
		var said []string
		for _, t := range termsetup.Detect(sys) {
			if plan := termsetup.Setup(t, sys); plan.Refused == "" && len(plan.Changes) > 0 && len(plan.Missing) > 0 {
				said = append(said, t.Name+" does not give the app "+strs.And(plan.Missing)+".")
			}
		}
		if len(said) == 0 {
			return nil
		}
		return func() tea.Cmd {
			return kit.WM.Toast(strings.Join(said, " ")+" /terminal-setup sets it up.", wm.Info, wm.DefaultToastTTL)
		}
	})
}
