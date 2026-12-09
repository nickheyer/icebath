package app

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Row kinds on a profile page
const (
	rowSwitch  = "switch"
	rowStartup = "startup"
	rowRename  = "rename"
	rowExport  = "export"
	rowShell   = "shell"
	rowBundled = "bundled"
	rowSync    = "sync"
	rowDetails = "details"
	rowDist    = "distribution"
	rowUpdate  = "update"
	rowDelete  = "delete"
)

// pageRows returns the ordered row kinds shown for a profile.
func pageRows(row *profilev1.Profile, hasOthers bool) []string {
	var rows []string
	if !row.GetActive() {
		rows = append(rows, rowSwitch)
	}
	rows = append(rows, rowStartup, rowRename, rowExport, rowShell, rowBundled)
	if row.GetSyncImports() || hasOthers {
		rows = append(rows, rowSync)
	}
	rows = append(rows, rowDetails)
	if row.GetDistribution() != "" {
		rows = append(rows, rowDist, rowUpdate)
	}
	if !row.GetDefault() && !row.GetActive() {
		rows = append(rows, rowDelete)
	}
	return rows
}

// The first line of a profile's page: whether this terminal and new terminals use it, and which other terminals do
func standing(row *profilev1.Profile) string {
	said := "This terminal uses another profile."
	switch name := row.GetName(); {
	case row.GetActive() && row.GetSticky():
		said = "This terminal uses " + name + ", and new terminals start with it."
	case row.GetActive():
		said = "This terminal uses " + name + "."
	case row.GetSticky():
		said = "New terminals start with " + name + "."
	}
	return joined(said, elsewhere(row))
}

// page opens the page for one profile over the hub
func (p *profiles) page(name string) tea.Cmd {
	return p.hub.Push(p.pageList(name))
}

// pageList returns one profile's page, read again with the profiles.
func (p *profiles) pageList(name string) *cards.List {
	t := p.kit.Env.Theme
	var shown []string
	// drawn keeps the cells last given to the list, and of keeps the profile behind them. The list gets the same slice again while the
	// profile and the cells are unchanged
	var drawn [][]string
	var of *profilev1.Profile
	now := func() *profilev1.Profile { return p.find(name) }
	title := name
	if row := now(); row != nil {
		title = label(row)
	}
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Profiles,
		Key:     "profiles:" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			if row := now(); row != nil {
				return []string{standing(row)}
			}
			return nil
		},
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			row := now()
			if row == nil {
				shown, drawn, of = nil, nil, nil
				return nil
			}
			kinds := pageRows(row, len(p.rows) > 1)
			cells := make([][]string, len(kinds))
			for i, kind := range kinds {
				cells[i] = p.pageCells(row, kind, t)
			}
			if row != of {
				drawn = nil
			}
			drawn, shown, of = same(kinds, shown, cells, drawn), kinds, row
			return drawn
		},
		Group: func(i int) string {
			switch shown[i] {
			case rowDist, rowUpdate:
				return "Distribution"
			}
			return ""
		},
		Detail: func(i int) []string {
			if row := now(); row != nil {
				return p.pageDetail(row, shown[i])
			}
			return nil
		},
		Facts: func(i int) []render.Fact {
			if row := now(); row != nil {
				return p.pageFacts(row, shown[i])
			}
			return nil
		},
		Empty: func() string { return "There is no profile " + name + "." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if row := now(); row != nil && i >= 0 && i < len(shown) {
				return p.pageHints(row, shown[i])
			}
			return nil
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if row := now(); row != nil {
					return p.act(l, row, shown[i])
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	p.views.Add(list)
	return list
}

func (p *profiles) pageCells(row *profilev1.Profile, kind string, t theme.Theme) []string {
	opens := render.Dim(t.Glyphs.Forward, t)
	switch kind {
	case rowSwitch:
		return []string{"Switch", "", ""}
	case rowStartup:
		return []string{"Startup profile", "", strs.OnOff(row.GetSticky())}
	case rowRename:
		return []string{"Rename", "", ""}
	case rowExport:
		return []string{"Export", opens, ""}
	case rowShell:
		return []string{"Shell command", "", strs.OnOff(p.aliases[row.GetName()] != "")}
	case rowBundled:
		return []string{"Bundled skills", "", strs.OnOff(row.GetBundled())}
	case rowSync:
		return []string{"Sync imports", "", strs.OnOff(row.GetSyncImports())}
	case rowDetails:
		return []string{"Details", "", render.Dim(filepath.Clean(row.GetPath()), t)}
	case rowDist:
		return []string{"Distribution details", opens, render.Dim(row.GetDistribution(), t)}
	case rowUpdate:
		return []string{"Update", "", ""}
	}
	return []string{"Delete", "", ""}
}

// pageDetail returns the lines under a profile page's rows about the selected row.
func (p *profiles) pageDetail(row *profilev1.Profile, kind string) []string {
	t := p.kit.Env.Theme
	name := row.GetName()
	switch kind {
	case rowSwitch:
		return []string{"Switch this terminal to " + name + ". Other terminals keep their profile."}
	case rowStartup:
		return []string{"Use " + name + " by default in new terminals. Terminals already open keep their current profile."}
	case rowRename:
		if row.GetDefault() {
			return []string{"Set or clear the default profile's display name. Its folder remains default."}
		}
		return []string{"Renames its sessions and shell command too. Active sessions stop during the rename."}
	case rowExport:
		return []string{"Export settings, skills and appearance. Keys and sessions are excluded."}
	case rowShell:
		return []string{"A command named " + name + " that opens icebath on this profile."}
	case rowBundled:
		return render.Blocks(
			[]string{"Install and update bundled skills, including optional ones."},
			[]string{render.Dim("Takes effect after restart.", t)},
		)
	case rowSync:
		return []string{"Keep imported settings synced with other agents."}
	case rowDetails:
		return nil
	case rowDist:
		return []string{"Requirements and source."}
	case rowUpdate:
		return []string{"Update " + row.GetDistribution() + " while keeping sessions, memories and keys."}
	}
	return []string{"Delete " + name + " and all its data, stopping active sessions."}
}

// pageFacts returns the labeled values under a profile page's rows: the switch and export rows' slash commands, and the profile's facts on
// the details row.
func (p *profiles) pageFacts(row *profilev1.Profile, kind string) []render.Fact {
	switch kind {
	case rowSwitch:
		return []render.Fact{{Label: "Command", Value: "/profiles " + row.GetName()}}
	case rowExport:
		return []render.Fact{{Label: "Command", Value: "/export " + row.GetName()}}
	case rowDetails:
		return p.facts(row)
	}
	return nil
}

// facts returns a profile's labeled values: its folder, model and skills, its files, its distribution, its shell command and former names.
func (p *profiles) facts(row *profilev1.Profile) []render.Fact {
	there := func(yes bool) string {
		if yes {
			return "Present"
		}
		return "Not created yet"
	}
	model := row.GetModel()
	if model != "" && row.GetProvider() != "" {
		model += " · " + row.GetProvider()
	}
	dist := row.GetDistribution()
	command := p.aliases[row.GetName()]
	if path, err := profile.AliasPath(command); command != "" && err == nil {
		command += " in " + filepath.Clean(path)
	}
	return []render.Fact{{Label: "Folder", Value: filepath.Clean(row.GetPath())}, {Label: "Model", Value: model},
		{Label: "Skills", Value: strconv.Itoa(int(row.GetSkills()))}, {Label: "Keys file", Value: there(row.GetHasEnv())},
		{Label: "SOUL.md", Value: there(row.GetHasSoul())}, {Label: "Distribution", Value: dist},
		{Label: "Installed from", Value: row.GetDistributionSource()}, {Label: "Shell command", Value: command},
		{Label: "Was called", Value: strings.Join(row.GetPreviousNames(), ", ")}}
}

func (p *profiles) pageHints(row *profilev1.Profile, kind string) []wm.Hint {
	switch kind {
	case rowSwitch:
		return []wm.Hint{{Action: "hub.use", Label: "switch"}}
	case rowStartup:
		if row.GetSticky() && row.GetDefault() {
			return nil
		}
		return []wm.Hint{{Action: "hub.use", Label: turn(row.GetSticky())}}
	case rowRename:
		return []wm.Hint{{Action: "hub.use", Label: "rename"}}
	case rowExport, rowDist:
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	case rowShell:
		return []wm.Hint{{Action: "hub.use", Label: turn(p.aliases[row.GetName()] != "")}}
	case rowBundled:
		return []wm.Hint{{Action: "hub.use", Label: turn(row.GetBundled())}}
	case rowSync:
		return []wm.Hint{{Action: "hub.use", Label: turn(row.GetSyncImports())}}
	case rowDetails:
		return nil
	case rowUpdate:
		return []wm.Hint{{Action: "hub.use", Label: "update"}}
	}
	return []wm.Hint{{Action: "hub.use", Label: "delete"}}
}

// turn returns the Enter hint for a switch: disable when the switch is on, and enable when it is off
func turn(on bool) string {
	if on {
		return "disable"
	}
	return "enable"
}

// act runs the Enter action for a row kind on a profile page
func (p *profiles) act(l *cards.List, row *profilev1.Profile, kind string) tea.Cmd {
	switch kind {
	case rowSwitch:
		return p.use(row.GetName())
	case rowStartup:
		return p.startup(row)
	case rowRename:
		return p.rename(row, l)
	case rowExport:
		return p.export(row)
	case rowShell:
		return p.shell(row)
	case rowBundled:
		return p.bundled(row)
	case rowSync:
		return p.syncImports(row)
	case rowDist:
		return p.info(row)
	case rowUpdate:
		return p.askUpdate(row)
	case rowDelete:
		return p.remove(l, row, l)
	}
	return nil
}

// rename renames a profile, including the profile this terminal uses, or sets the display name for the default profile. The shell command
// follows the new name, and icebath reports every failure
func (p *profiles) rename(row *profilev1.Profile, page *cards.List) tea.Cmd {
	field := cards.Field{Label: "Profile name", Value: row.GetName(), Select: true, Help: "Lowercase letters, digits and dashes.",
		Check: func(value string) string {
			if _, err := profile.Canon(strings.TrimSpace(value)); err != nil {
				return lang.Reason(err)
			}
			return ""
		}}
	ask := p.kit.Ask
	if row.GetDefault() {
		// The default profile only takes a name to show, and gives it up for an empty one
		field = cards.Field{Label: "Display name", Value: row.GetDisplayName(), Select: true, Help: "Its folder keeps its name."}
		ask = p.kit.AskAny
	}
	return ask(p.hub, "Rename "+label(row), field, "Rename", func(name string) tea.Cmd {
		if name == row.GetName() && !row.GetDefault() || row.GetDefault() && name == row.GetDisplayName() {
			return nil
		}
		// Renames it, going ahead while other terminals use it once the user said to. A rename that found terminals on it changed
		// nothing, and asks whether they should follow it to the new name
		var run func(others bool) tea.Cmd
		run = func(others bool) tea.Cmd {
			p.hub.Busy("Renaming " + row.GetName() + "...")
			return tui.Call(p.hub, func() (*profilev1.RenameResponse, error) {
				return p.service.Rename(p.kit.Env.Ctx, &profilev1.RenameRequest{Old: row.GetName(), New: name, Others: others})
			}, func(done *profilev1.RenameResponse) tea.Cmd {
				p.hub.Quiet()
				if windows := done.GetWindows(); windows > 0 {
					on := p.list
					if page != nil {
						on = page
					}
					on.Confirm(cards.Question{Text: joined(elsewhere(&profilev1.Profile{Name: row.GetName(), Windows: windows}),
						"They follow it to "+name+". Rename it anyway?"), Verb: "Rename"}, func() tea.Cmd { return run(true) })
					return nil
				}
				return p.renamed(row, page, done)
			})
		}
		return run(false)
	})
}

// Says how a rename went and moves the page and the screens that follow the profile in use to the new name. The server moved its shell
// command and says what failed
func (p *profiles) renamed(row *profilev1.Profile, page *cards.List, done *profilev1.RenameResponse) tea.Cmd {
	renamed := done.GetName()
	switch {
	case row.GetDefault() && renamed == profile.Default:
		return tea.Batch(p.load(nil), p.hub.Done("The default profile is shown as default again."))
	case row.GetDefault():
		return tea.Batch(p.load(nil), p.hub.Done("The default profile is shown as "+renamed+" now."))
	}
	failed := done.GetFailed()
	cmds := []tea.Cmd{p.load(func() tea.Cmd {
		p.point(renamed)
		return nil
	})}
	// The profile page reopens under the new name
	if page != nil {
		cmds = append(cmds, p.hub.Close(page), p.hub.Push(p.pageList(renamed)))
	}
	// Screens that follow the profile in use learn the new name
	if row.GetActive() {
		cmds = append(cmds, p.kit.Changed(profileconfig.Active, strconv.Quote(renamed)))
	}
	told := "Renamed " + row.GetName() + " to " + renamed + "."
	if joined(failed...) != "" {
		return tea.Batch(append(cmds, p.hub.Fail(joined(told, joined(failed...))))...)
	}
	return tea.Batch(append(cmds, p.hub.Done("Renamed "+row.GetName()+" to "+renamed+", with its sessions and shell command."))...)
}

// remove asks before a profile is deleted, saying what is deleted with it, then reports what failed. The profile's page closes with it.
func (p *profiles) remove(l *cards.List, row *profilev1.Profile, page *cards.List) tea.Cmd {
	switch {
	case row.GetDefault():
		return p.hub.Say("The default profile can't be deleted.", cards.NoteInfo)
	case row.GetActive():
		return p.hub.Say("This terminal uses "+row.GetName()+", so it can't be deleted. Switch to another profile first.", cards.NoteInfo)
	}
	name := row.GetName()
	what := "This deletes its settings, keys, sessions, skills and files"
	if alias := p.aliases[name]; alias != "" {
		what += ", plus the shell command " + alias
	}
	// The terminals on this profile that the user saw in the question move to the default profile. When more terminals arrive meanwhile,
	// the user gets asked again
	moving := func(windows int32) string {
		return joined(elsewhere(&profilev1.Profile{Name: name, Windows: windows}), "They move to the default profile.")
	}
	question := "Delete " + name + " for good? " + what + "."
	if windows := row.GetWindows(); windows > 0 {
		question = joined(question, moving(windows))
	}
	var run func(others bool) tea.Cmd
	run = func(others bool) tea.Cmd {
		p.hub.Busy("Deleting " + name + "...")
		return tui.Call(p.hub, func() (*profilev1.DeleteResponse, error) {
			return p.service.Delete(p.kit.Env.Ctx, &profilev1.DeleteRequest{Name: name, Others: others})
		}, func(done *profilev1.DeleteResponse) tea.Cmd {
			p.hub.Quiet()
			if windows := done.GetWindows(); windows > 0 {
				l.Confirm(cards.Question{Text: joined(moving(windows), "Delete "+name+" anyway?"), Verb: "Delete", Deletes: true},
					func() tea.Cmd { return run(true) })
				return nil
			}
			// The server removed the shell command with the profile and says what failed
			failed := done.GetFailed()
			cmds := []tea.Cmd{p.load(nil)}
			if page != nil {
				cmds = append(cmds, p.hub.Close(page))
			}
			told := "Deleted " + name + "."
			// A folder that could not be removed is always reported, along with the other failures and the step that fixes it
			if failure := done.GetFailure(); failure != "" {
				failed = append(failed, failure, "Remove "+filepath.Clean(done.GetPath())+" yourself.")
			}
			if joined(failed...) != "" {
				return tea.Batch(append(cmds, p.hub.Fail(joined(told, joined(failed...))))...)
			}
			return tea.Batch(append(cmds, p.hub.Done(told))...)
		})
	}
	l.Confirm(cards.Question{Text: question, Verb: "Delete", Deletes: true}, func() tea.Cmd { return run(row.GetWindows() > 0) })
	return nil
}

// Makes the shell command that opens a profile, or removes it
func (p *profiles) shell(row *profilev1.Profile) tea.Cmd {
	alias := p.aliases[row.GetName()]
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (string, error) {
		if alias != "" {
			if _, err := profile.RemoveAlias(alias); err != nil {
				return "", errors.New("The shell command " + alias + " could not be removed. " + strs.Full(lang.Reason(err)))
			}
			return "Shell command is now Off. " + alias + " no longer opens icebath.", nil
		}
		done, failed := profile.Command(row.GetName())
		if failed != "" {
			return "", errors.New(failed)
		}
		return done, nil
	}, func(done string) tea.Cmd {
		return tea.Batch(p.load(nil), p.hub.Done(done))
	})
}

// Gives a profile every bundled skill, or only the essential ones
func (p *profiles) bundled(row *profilev1.Profile) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*profilev1.BundledResponse, error) {
		return p.service.Bundled(p.kit.Env.Ctx, &profilev1.BundledRequest{Name: row.GetName(), On: !row.GetBundled()})
	}, func(response *profilev1.BundledResponse) tea.Cmd {
		return tea.Batch(p.load(nil), p.hub.Done(response.GetNote()))
	})
}

// syncImports starts or stops a profile pulling the imports that the profile in use brings in from other agents
func (p *profiles) syncImports(row *profilev1.Profile) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*profilev1.SyncImportsResponse, error) {
		return p.service.SyncImports(p.kit.Env.Ctx, &profilev1.SyncImportsRequest{Name: row.GetName(), On: !row.GetSyncImports()})
	}, func(response *profilev1.SyncImportsResponse) tea.Cmd {
		return tea.Batch(p.load(nil), p.hub.Done(response.GetNote()))
	})
}

// info shows a page about a profile's distribution and its requirements.
func (p *profiles) info(row *profilev1.Profile) tea.Cmd {
	p.hub.Busy("Reading the distribution...")
	return tui.Call(p.hub, func() (*profilev1.InfoResponse, error) {
		return p.service.Info(p.kit.Env.Ctx, &profilev1.InfoRequest{Name: row.GetName()})
	}, func(response *profilev1.InfoResponse) tea.Cmd {
		if !response.GetFound() {
			return p.hub.Fail(row.GetName() + " has no distribution.yaml, so it was not installed from a distribution.")
		}
		m := response.GetManifest()
		return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Distribution details", Key: "distribution:" + row.GetName(),
			Lines: func(w int) []string { return manifestLines(m, w, p.kit.Env.Theme) }}))
	})
}

// askUpdate asks how to update a profile from its distribution, as the last question before the update runs. The user either keeps the
// profile settings unchanged, which is the default, or replaces them with the distribution settings
func (p *profiles) askUpdate(row *profilev1.Profile) tea.Cmd {
	const keep, replace = "keep", "replace"
	choices := []tui.Choice{
		{ID: keep, Title: "Keep my settings", Detail: "config.yaml is not changed"},
		{ID: replace, Title: "Replace settings", Detail: "The distribution's config.yaml replaces yours"},
	}
	intro := []string{"Get " + row.GetDistribution() + " again from where it came from. Its own files are replaced, and your sessions, memories and keys stay."}
	return p.kit.PickFrom(p.hub, "Update "+row.GetName(), intro, "update", choices, keep, func(choice tui.Choice) tea.Cmd {
		return p.update(row, choice.ID == replace)
	})
}

// update pulls the profile distribution again and keeps the profile config.yaml unless settings asks for the distribution copy instead
func (p *profiles) update(row *profilev1.Profile, settings bool) tea.Cmd {
	p.hub.Busy("Updating " + row.GetName() + " from its distribution...")
	return tui.Call(p.hub, func() (*profilev1.UpdateResponse, error) {
		return p.service.Update(p.kit.Env.Ctx, &profilev1.UpdateRequest{Name: row.GetName(), ForceConfig: settings})
	}, func(response *profilev1.UpdateResponse) tea.Cmd {
		m := response.GetPlan().GetManifest()
		told := "Updated " + m.GetName() + version(m.GetVersion()) + "."
		if response.GetPlan().GetPreservesConfig() {
			told += " Your settings in config.yaml were not changed."
		} else {
			told += " Its settings replaced yours in config.yaml."
		}
		if response.GetPlan().GetHasCron() {
			told += " Its scheduled jobs were updated too, and they are in /cron."
		}
		return tea.Batch(p.load(nil), p.hub.Done(told))
	})
}

// needs returns what a distribution requirement needs, in a few words.
func needs(requirement *profilev1.Requirement) string {
	switch {
	case requirement.GetSet():
		return "set"
	case requirement.GetRequired():
		return "needed, not set"
	}
	return "not set"
}

// manifestLines returns a distribution's lines at width w: its name, version and description, its facts, and a section for its keys.
func manifestLines(m *profilev1.Manifest, w int, t theme.Theme) []string {
	head := []string{render.Heading(m.GetName()+version(m.GetVersion()), t)}
	if m.GetDescription() != "" {
		head = append(head, m.GetDescription())
	}
	// Its own files are the files that an update or an install over the profile replaces
	facts := []render.Fact{{Label: "Made by", Value: m.GetAuthor()}, {Label: "License", Value: m.GetLicense()},
		{Label: "Needs icebath", Value: m.GetRequires()}, {Label: "From", Value: m.GetSource()}, {Label: "Installed", Value: m.GetInstalledAt()},
		{Label: "Its own files", Value: strings.Join(m.GetOwned(), ", ")}}
	var keys []render.Fact
	for _, requirement := range m.GetEnv() {
		said := strs.Capital(needs(requirement))
		if about := requirement.GetDescription(); about != "" {
			said += ". " + strings.TrimSuffix(about, ".")
		}
		if def := requirement.GetDefault(); def != "" {
			said += ". Default: " + def
		}
		keys = append(keys, render.Fact{Label: requirement.GetName(), Value: said})
	}
	return render.Blocks(head, render.Facts(facts, w, t), render.Section("Keys it uses", render.Facts(keys, w, t), t))
}

// version returns the version text shown after a distribution name, or an empty string when the distribution has no version
func version(v string) string {
	if v == "" {
		return ""
	}
	return ", version " + v
}
