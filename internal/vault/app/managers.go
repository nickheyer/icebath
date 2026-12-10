package app

import (
	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	vaultv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// managerWords returns the password manager state in the shared wording that every page uses, colored by the state: In use, Off,
// Unavailable for a missing one that says why, or Not installed
func managerWords(source *vaultv1.Source, t theme.Theme) string {
	switch {
	case source.GetState() == "on":
		return render.Good("In use", t)
	case source.GetState() == "off":
		return "Off"
	case source.GetMissing() != "":
		return render.Warm("Unavailable", t)
	}
	return render.Warm("Not installed", t)
}

// managerAct is the action for a row on a password manager page
type managerAct int

const (
	optionRow managerAct = iota
	unlockRow
	lockRow
	turnRow
)

// managerRow is a row on a password manager page: unlock or lock, turn on or off, an option, or the advanced options row with its cells
type managerRow struct {
	act      managerAct
	setting  *configv1.Setting
	advanced bool
	cells    []string
}

// managerSection returns the settings section for the named password manager
func managerSection(name string) string {
	return vaultconfig.Key + "." + name
}

// managerPage opens a password manager page over the first view: a sentence with the manager state, rows to unlock or lock the manager
// and to turn it on or off, then its options
func (p *page) managerPage(name string) tea.Cmd {
	source := p.source(name)
	if source == nil {
		return nil
	}
	t := p.kit.Env.Theme
	section := managerSection(name)
	enabled := vaultconfig.Of(name, vaultconfig.Enabled)
	var shown []managerRow
	var view *cards.List
	opened := false
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		OnFocus: func(*cards.List) tea.Cmd {
			if !opened || p.hub.Top() != view {
				return nil
			}
			opened = false
			return p.load(nil)
		},
		Title:   source.GetDisplayName(),
		Glyph:   t.Glyphs.Keys,
		Key:     Screen + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return p.managerState(name) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = nil
			now := p.source(name)
			if now == nil {
				return nil
			}
			switch {
			case now.GetState() != "on" || now.GetReady():
			case now.GetLocked():
				shown = append(shown, managerRow{act: unlockRow})
			default:
				shown = append(shown, managerRow{act: lockRow})
			}
			if now.GetState() != "missing" {
				shown = append(shown, managerRow{act: turnRow})
			}
			options, advanced, _ := p.sectionOptions(section, enabled)
			for _, setting := range options {
				shown = append(shown, managerRow{setting: setting})
			}
			if advanced != nil {
				shown = append(shown, managerRow{advanced: true, cells: advanced})
			}
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.managerCells(now, r)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].setting != nil || shown[i].advanced {
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string {
			now := p.source(name)
			switch r := shown[i]; {
			case r.act == unlockRow:
				return []string{"Enter your " + now.GetDisplayName() + " master password to unlock autofill."}
			case r.act == lockRow:
				return []string{"Lock this password manager. The agent will ask you to unlock it the next time it needs to sign in."}
			case r.act == turnRow && now.GetState() == "on":
				return []string{"Stop the agent from filling in your " + now.GetDisplayName() + " accounts."}
			case r.act == turnRow:
				return []string{"Let the agent fill in your " + now.GetDisplayName() + " accounts."}
			case r.setting != nil:
				return p.options.Detail(r.setting)
			}
			return []string{"Advanced " + now.GetDisplayName() + " settings."}
		},
		Facts: func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty: func() string {
			return tui.Waiting(p.loaded, p.err, "There is no password manager "+source.GetDisplayName()+".")
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch r := shown[i]; {
			case r.act == unlockRow:
				return []wm.Hint{{Action: "hub.use", Label: "unlock"}}
			case r.act == lockRow:
				return []wm.Hint{{Action: "hub.use", Label: "lock"}}
			case r.act == turnRow && p.source(name).GetState() == "on":
				return []wm.Hint{{Action: "hub.use", Label: "disable"}}
			case r.act == turnRow:
				return []wm.Hint{{Action: "hub.use", Label: "enable"}}
			case r.setting != nil:
				return p.options.Hints(r.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				now := p.source(name)
				if now == nil {
					return nil
				}
				switch r := shown[i]; {
				case r.act == unlockRow:
					return p.unlock(now)
				case r.act == lockRow:
					return p.change("Locking "+now.GetDisplayName()+"...", func() (string, error) {
						_, err := p.service.Lock(p.kit.Env.Ctx, &vaultv1.LockRequest{Profile: p.profile, Name: name})
						return now.GetDisplayName() + " is locked. The agent asks you to unlock it when it needs to sign in.", err
					})
				case r.act == turnRow:
					on := now.GetState() != "on"
					return p.change("Saving...", func() (string, error) {
						set, err := p.service.SetSource(p.kit.Env.Ctx, &vaultv1.SetSourceRequest{Profile: p.profile, Name: name, On: on})
						if on {
							return set.GetDisplayName() + " is now In use.", err
						}
						return set.GetDisplayName() + " is now Off.", err
					})
				case r.setting != nil:
					opened = true
					return p.options.Change(r.setting)
				}
				if _, _, open := p.sectionOptions(section, enabled); open != nil {
					opened = true
					return open()
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

func (p *page) managerCells(source *vaultv1.Source, r managerRow) []string {
	switch {
	case r.act == unlockRow:
		return []string{"Unlock", "", ""}
	case r.act == lockRow:
		return []string{"Lock", "", ""}
	case r.act == turnRow && source.GetState() == "on":
		return []string{"Disable", "", ""}
	case r.act == turnRow:
		return []string{"Enable", "", ""}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return r.cells
}

// managerState returns the first line on a password manager page: a sentence with the manager state
func (p *page) managerState(name string) []string {
	source := p.source(name)
	if source == nil {
		return nil
	}
	t := p.kit.Env.Theme
	switch {
	case source.GetState() == "missing" && source.GetMissing() != "":
		return []string{render.Warm(source.GetMissing(), t)}
	case source.GetState() == "missing":
		return []string{render.Warm("Password manager not found. Check your PATH or the program path in the settings below.", t)}
	case source.GetState() == "off":
		return []string{"Autofill is off for accounts in this password manager."}
	case source.GetReady():
		return []string{render.Good("In use.", t) + " No unlock needed."}
	case source.GetLocked():
		return []string{render.Good("In use.", t) + " Locked: the agent asks you to unlock it when it needs to sign in."}
	}
	return []string{render.Good("In use.", t) + " Unlocked until icebath exits or the unlock times out."}
}

// unlock asks for the password manager master password and unlocks the manager with it
func (p *page) unlock(source *vaultv1.Source) tea.Cmd {
	name, title := source.GetName(), source.GetDisplayName()
	field := cards.Field{Label: "Password", Kind: cards.FieldSecret,
		Help: "Your " + title + " master password. It stays in memory only until icebath exits or the unlock times out."}
	return p.kit.Ask(p.hub, "Unlock "+title, field, "Unlock", func(master string) tea.Cmd {
		return p.change("Unlocking "+title+"...", func() (string, error) {
			_, err := p.service.Unlock(p.kit.Env.Ctx, &vaultv1.UnlockRequest{Profile: p.profile, Name: name, MasterPassword: master})
			return title + " is unlocked until icebath sits idle.", err
		})
	})
}
