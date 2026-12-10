package app

import (
	tea "charm.land/bubbletea/v2"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen IDs for Helper models and Subagents, plus the job target for the method picker.
const (
	helperScreen   = "auxiliary"
	subagentScreen = "delegation"
	jobMethod      = "method"
)

// helperArea returns the Helper models screen.
func (d *desk) helperArea() tui.Screen {
	return tui.Screen{
		ID:    helperScreen,
		Group: tui.GroupModels,
		Order: 30,
		Title: "Helper models",
		Short: "Choose models for helper tasks",
		Area:  auxiliaryconfig.Key,
		Pages: d.helperPages,
		Open:  func(kit *tui.Kit, argument string) tea.Cmd { return d.openHelpers(kit, argument) },
	}
}

// subagentArea returns the Subagents screen.
func (d *desk) subagentArea() tui.Screen {
	return tui.Screen{
		ID:      subagentScreen,
		Group:   tui.GroupAbilities,
		Order:   70,
		Title:   "Subagents",
		Short:   "Configure subagent models and limits",
		Area:    delegationconfig.Key,
		Pickers: map[string]tui.Picker{delegationconfig.PickMethod: d.methodPicker()},
		Pages:   d.subagentPages,
		Open:    func(kit *tui.Kit, argument string) tea.Cmd { return d.openSubagents(kit, argument) },
	}
}

// openHelpers opens the Helper models screen and pushes any requested job subpage.
func (d *desk) openHelpers(kit *tui.Kit, argument string) tea.Cmd {
	name, job := pageArgument(argument)
	var options *configapp.Rows
	var jobs []*configv1.Section
	loaded := false
	// failed stores the last settings read error while the empty view displays a static fallback.
	var failed error
	var hub *cards.Hub
	var read func(job string) tea.Cmd
	// moved increments whenever displayed data changes.
	var moved uint64
	made := func() uint64 { return moved + readsOf(options) }
	noted := false
	list := pageList(kit, pageSpec{
		title: "Helper models",
		key:   helperScreen,
		rows: func() []pageRow {
			if !loaded {
				return nil
			}
			var rows []pageRow
			for _, job := range jobs {
				rows = append(rows, jobRow(kit, hub, options, job, made))
			}
			everyday, advanced := options.Own(auxiliaryconfig.Key)
			rows = append(rows, optionRows(options, "Options", everyday...)...)
			if cells, open, ok := options.OwnAdvanced(auxiliaryconfig.Key); ok {
				return append(rows, advancedRow(cells, open, ok, "Advanced settings.")...)
			}
			return append(rows, optionRows(options, "Options", advanced...)...)
		},
		empty: func() string { return tui.Waiting(loaded, failed, "") },
		refresh: func() tea.Cmd {
			hub.Busy("Refreshing helper models...")
			noted = true
			return read("")
		},
		made: made,
	})
	hub, cmd := kit.Show(helperScreen, list)
	options = configapp.NewRows(kit, hub, d.settings, name)
	options.Watch(list)
	// endNote clears the active refresh status message.
	endNote := func() {
		if noted {
			noted = false
			if hub.Waiting() {
				hub.Quiet()
			}
		}
	}
	// read loads helper sections and settings, then pushes the requested job page.
	read = func(job string) tea.Cmd {
		return tui.Async(func() func() tea.Cmd {
			listed, err := d.settings.List(kit.Env.Ctx, &configv1.ListRequest{Profile: name})
			return func() tea.Cmd {
				moved++
				if failed = err; err != nil {
					endNote()
					loaded = false
					list.Refresh()
					return hub.Fail(lang.Reason(err))
				}
				jobs = nil
				for _, section := range listed.GetSections() {
					if section.GetParent() == auxiliaryconfig.Key {
						jobs = append(jobs, section)
					}
				}
				return options.Load(func() tea.Cmd {
					endNote()
					loaded = true
					moved++
					list.Refresh()
					for _, section := range jobs {
						if job != "" && section.GetKey() == job {
							return hub.Push(jobPage(kit, options, section, made))
						}
					}
					return nil
				})
			}
		})
	}
	return tea.Batch(cmd, read(job))
}

// jobRow builds a summary row for a helper job.
func jobRow(kit *tui.Kit, hub *cards.Hub, options *configapp.Rows, job *configv1.Section, made func() uint64) pageRow {
	key := job.GetKey()
	model := options.Setting(key + "." + auxiliaryconfig.Model)
	cells := []string{job.GetTitle(), "", ""}
	if model != nil {
		shown := options.Cells(model)
		cells[1], cells[2] = shown[1], shown[2]
	}
	return pageRow{group: "Jobs", cells: cells, detail: []string{job.GetDescription() + "."}, words: job.GetDescription(),
		hints: []wm.Hint{{Action: "hub.use", Label: "open"}}, use: func(*cards.List) tea.Cmd { return hub.Push(jobPage(kit, options, job, made)) }}
}

// jobPage builds the settings subpage for a helper job.
func jobPage(kit *tui.Kit, options *configapp.Rows, job *configv1.Section, made func() uint64) *cards.List {
	key := job.GetKey()
	list := pageList(kit, pageSpec{
		title: job.GetTitle(),
		key:   helperScreen + ":" + key,
		intro: func() []string { return []string{job.GetDescription() + "."} },
		made:  made,
		rows: func() []pageRow {
			model := options.Setting(key + "." + auxiliaryconfig.Model)
			rows := optionRows(options, "", model)
			everyday, _ := options.Own(key, key+"."+auxiliaryconfig.Model)
			rows = append(rows, optionRows(options, "", everyday...)...)
			cells, open, ok := options.OwnAdvanced(key, key+"."+auxiliaryconfig.Model)
			return append(rows, advancedRow(cells, open, ok, "Time limits, extra request fields, and fallback models.")...)
		},
	})
	options.Watch(list)
	return list
}

// openSubagents opens the Subagents settings screen and optionally opens the method picker.
func (d *desk) openSubagents(kit *tui.Kit, argument string) tea.Cmd {
	name, job := pageArgument(argument)
	var options *configapp.Rows
	loaded := false
	// failed stores the last settings read error while the empty view displays a static fallback.
	var failed error
	var read func(job string) tea.Cmd
	var hub *cards.Hub
	// moved increments whenever displayed data changes.
	var moved uint64
	noted := false
	list := pageList(kit, pageSpec{
		title: "Subagents",
		key:   subagentScreen,
		intro: func() []string {
			return []string{"Subagents handle delegated tasks independently from the parent session."}
		},
		rows: func() []pageRow {
			if !loaded {
				return nil
			}
			everyday, _ := options.Own(delegationconfig.Key)
			rows := optionRows(options, "", everyday...)
			cells, open, ok := options.OwnAdvanced(delegationconfig.Key)
			return append(rows, advancedRow(cells, open, ok, "Advanced settings.")...)
		},
		empty: func() string { return tui.Waiting(loaded, failed, "") },
		refresh: func() tea.Cmd {
			hub.Busy("Refreshing subagent settings...")
			noted = true
			return read("")
		},
		made: func() uint64 { return moved + readsOf(options) },
	})
	hub, cmd := kit.Show(subagentScreen, list)
	options = configapp.NewRows(kit, hub, d.settings, name)
	options.Watch(list)
	// endNote clears the active refresh status message.
	endNote := func() {
		if noted {
			noted = false
			if hub.Waiting() {
				hub.Quiet()
			}
		}
	}
	// read loads settings and opens the method picker if requested.
	read = func(job string) tea.Cmd {
		return tui.Async(func() func() tea.Cmd {
			_, err := d.settings.Get(kit.Env.Ctx, &configv1.GetRequest{Key: delegationconfig.Backend, Profile: name})
			return func() tea.Cmd {
				moved++
				if failed = err; err != nil {
					endNote()
					loaded = false
					list.Refresh()
					return hub.Fail(lang.Reason(err))
				}
				return options.Load(func() tea.Cmd {
					endNote()
					loaded = true
					moved++
					list.Refresh()
					method := options.Setting(delegationconfig.Backend)
					if job != jobMethod || method == nil {
						return nil
					}
					hub.Direct()
					return options.Change(method)
				})
			}
		})
	}
	return tea.Batch(cmd, read(job))
}
